package supervisor

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/internal/names"
	"github.com/zaentrum/live-worker/internal/paths"
)

// Handler is the supervisor's HTTP API:
//
//	POST /v1/segment   a segment of a rung (api.Request) → init ‖ fragment
//	POST /v1/init      a rung's init segment (api.Request without segment)
//	POST /v1/subtitle  a text subtitle stream as WebVTT (api.SubtitleRequest)
//	GET  /v1/status    the slots, queues and open circuits (JSON)
//	GET  /healthz      liveness: the supervisor runs
//	GET  /readyz       readiness: every lane with slots has one up
//	GET  /metrics      Prometheus
//
// /v1/ requires the bearer token when one is configured.
func (s *Supervisor) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("POST /v1/segment", s.auth(func(rw http.ResponseWriter, r *http.Request) { s.handleJob(rw, r, api.KindSegment) }))
	mux.Handle("POST /v1/init", s.auth(func(rw http.ResponseWriter, r *http.Request) { s.handleJob(rw, r, api.KindInit) }))
	mux.Handle("POST /v1/subtitle", s.auth(s.handleSubtitle))
	mux.Handle("GET /v1/status", s.auth(s.handleStatus))
	mux.HandleFunc("GET /healthz", func(rw http.ResponseWriter, _ *http.Request) {
		writeJSON(rw, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /readyz", func(rw http.ResponseWriter, _ *http.Request) {
		ok, why := s.Ready()
		status, body := http.StatusOK, map[string]any{"ready": ok}
		if !ok {
			status, body["reason"] = http.StatusServiceUnavailable, why
		}
		// Processes that did not end when killed, their slots given up.
		if n := s.leftBehind(); n > 0 {
			body["stuck"] = n
		}
		writeJSON(rw, status, body)
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.metrics.reg, promhttp.HandlerOpts{}))
	return mux
}

func (s *Supervisor) auth(h http.HandlerFunc) http.Handler {
	if s.cfg.Token == "" {
		return h
	}
	want := []byte("Bearer " + s.cfg.Token)
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			writeError(rw, &result{status: http.StatusUnauthorized, class: api.ClassUnauthorized,
				errBody: api.ErrorBody{Error: "a bearer token is required", Class: api.ClassUnauthorized}})
			return
		}
		h(rw, r)
	})
}

func writeJSON(rw http.ResponseWriter, status int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	_ = json.NewEncoder(rw).Encode(v)
}

func writeError(rw http.ResponseWriter, r *result) {
	if r.errBody.RetryAfterMs > 0 {
		rw.Header().Set("Retry-After", strconv.Itoa(max(1, (r.errBody.RetryAfterMs+999)/1000)))
	}
	if r.attempts > 0 {
		rw.Header().Set(api.HeaderAttempts, strconv.Itoa(r.attempts))
	}
	writeJSON(rw, r.status, r.errBody)
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %v", api.ErrBadRequest, err)
	}
	return nil
}

// storageAway is the answer for a source whose media root is not there or does
// not answer (503).
func storageAway() *result { return failure(api.ClassStorage, paths.ErrAway.Error(), 0) }

// refusal is the result for a request that cannot run: malformed (400),
// naming a path outside the roots (400), a source that is not there (422), one
// whose root does not answer (503) or could not be asked: busy (503), or past
// the request's deadline (504).
func refusal(err error) *result {
	var fault *names.Error
	if errors.As(err, &fault) && (fault.Answer == names.NotMounted || fault.Answer == names.StorageAway) {
		return storageAway()
	}
	if errors.Is(err, paths.ErrAway) {
		return storageAway()
	}
	if errors.Is(err, paths.ErrBusy) {
		return failure(api.ClassBusy, paths.ErrBusy.Error(), time.Second)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return failure(api.ClassDeadline, "deadline passed asking for the source", 0)
	}
	if errors.Is(err, os.ErrNotExist) {
		r := failure(api.ClassSource, err.Error(), 0)
		r.errBody.Scope = api.ScopeSource
		return r
	}
	if errors.Is(err, api.ErrBadRequest) {
		return failure(api.ClassBad, err.Error(), 0)
	}
	return failure(api.ClassSource, err.Error(), 0)
}

// deadline is a request's deadline: its own (at most the maximum), else the
// default.
func (s *Supervisor) deadline(ms int, def, most time.Duration) time.Time {
	d := def
	if ms > 0 {
		d = time.Duration(ms) * time.Millisecond
	}
	return time.Now().Add(min(d, most))
}

// local is the path a source has here: that of a name by the mount table, a
// full path as it is (name ""). From here on a job knows only the path: the
// places of the table are apart, so it says the volume with the file, and
// what is kept by file keeps two volumes apart.
func (s *Supervisor) local(value string) (path, name string, err error) {
	if named, _ := names.IsName(value); !named {
		return value, "", nil
	}
	path, err = s.cfg.Volumes.Path(value)
	return path, value, err
}

// logAway names the volume of a named source that was answered storage-away.
func logAway(name string, res *result, err error) {
	if name == "" || res.class != api.ClassStorage {
		return
	}
	volume, _, _ := strings.Cut(name, ":")
	why := api.ClassStorage
	var fault *names.Error
	if errors.As(err, &fault) {
		why = string(fault.Answer)
	}
	log.Printf("supervisor: volume %s: %s", volume, why)
}

// checked is the path check before a job, and the job's deadline. With several
// roots the deadline counts from before the check, which is waited for within
// it; with one from after it, however long it took. name is the name the path
// came by, "" for a full path.
func (s *Supervisor) checked(ctx context.Context, path, name string, ms int, def, most time.Duration) (time.Time, error) {
	deadline := s.deadline(ms, def, most)
	cctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if _, err := s.roots.Check(cctx, path); err != nil {
		if name != "" {
			err = s.roots.Named(cctx, s.cfg.Volumes, name, path, err)
		}
		return deadline, err
	}
	if !s.roots.Several() {
		deadline = s.deadline(ms, def, most)
	}
	return deadline, nil
}

// subtitleMax is the longest a subtitle job may take: a whole file's read in
// a lane of its own, else as long as any job, since it holds a slot audio
// waits for.
func (s *Supervisor) subtitleMax() time.Duration {
	if s.sub.size() > 0 {
		return s.cfg.SubtitleMaxDeadline
	}
	return s.cfg.MaxDeadline
}

// laneFor is the lane a track's jobs run in: video on the GPU slots (on the
// CPU ones when there are none), audio on the CPU slots (on the GPU ones when
// there are none), subtitles on their own slots (with the audio when there
// are none).
func (s *Supervisor) laneFor(track string) *lane {
	if track == api.TrackVideo {
		if s.gpu.size() > 0 {
			return s.gpu
		}
		return s.cpu
	}
	if track == "subtitle" && s.sub.size() > 0 {
		return s.sub
	}
	if s.cpu.size() > 0 {
		return s.cpu
	}
	return s.gpu
}

func (s *Supervisor) handleJob(rw http.ResponseWriter, r *http.Request, kind string) {
	t0 := time.Now()
	var req api.Request
	err := decode(r, &req)
	if err == nil {
		err = req.Normalize(kind)
	}
	var path, name string
	if err == nil {
		path, name, err = s.local(req.Source.Key())
	}
	var deadline time.Time
	if err == nil {
		if req.Source.IsRendition() {
			req.Source.Rendition = path
		} else {
			req.Source.Path = path
		}
		deadline, err = s.checked(r.Context(), path, name, req.DeadlineMs, s.cfg.Deadline, s.cfg.MaxDeadline)
	}
	track := req.Track
	if track == "" {
		track = api.TrackVideo
	}
	if err != nil {
		res := refusal(err)
		logAway(name, res, err)
		s.answer(rw, kind, track, res, false, t0)
		return
	}
	j := &job{kind: kind, path: "/v1/" + kind, track: req.Track, lane: s.laneFor(req.Track), source: req.Source.Key(),
		asked: cmp.Or(name, req.Source.Key()), key: req.Key(kind), priority: req.Priority, deadline: deadline}
	j.body = func(remaining time.Duration, silenceAt *int64) []byte {
		q := req
		q.DeadlineMs = max(1, int(remaining.Milliseconds()))
		q.SilenceAt = silenceAt
		b, _ := json.Marshal(q)
		return b
	}
	res, coalesced := s.execute(r.Context(), j)
	logAway(name, res, nil)
	s.answer(rw, kind, req.Track, res, coalesced, t0)
}

func (s *Supervisor) handleSubtitle(rw http.ResponseWriter, r *http.Request) {
	t0 := time.Now()
	var req api.SubtitleRequest
	err := decode(r, &req)
	if err == nil {
		err = req.Normalize()
	}
	var path, name string
	if err == nil {
		path, name, err = s.local(req.Source.Path)
	}
	var deadline time.Time
	if err == nil {
		req.Source.Path = path
		deadline, err = s.checked(r.Context(), path, name, req.DeadlineMs, s.cfg.SubtitleDeadline, s.subtitleMax())
	}
	if err != nil {
		res := refusal(err)
		logAway(name, res, err)
		s.answer(rw, api.KindSubtitle, "subtitle", res, false, t0)
		return
	}
	j := &job{kind: api.KindSubtitle, path: "/v1/subtitle", track: "subtitle", lane: s.laneFor("subtitle"),
		source: req.Source.Path, asked: cmp.Or(name, req.Source.Path), key: req.Key(), priority: api.PriorityPlayhead,
		deadline: deadline}
	j.body = func(remaining time.Duration, _ *int64) []byte {
		q := req
		q.DeadlineMs = max(1, int(remaining.Milliseconds()))
		b, _ := json.Marshal(q)
		return b
	}
	res, coalesced := s.execute(r.Context(), j)
	logAway(name, res, nil)
	s.answer(rw, api.KindSubtitle, "subtitle", res, coalesced, t0)
}

// answer writes a result and counts it.
func (s *Supervisor) answer(rw http.ResponseWriter, kind, track string, res *result, coalesced bool, t0 time.Time) {
	label := res.class
	if label == "" {
		label = "ok"
	}
	s.metrics.requests.WithLabelValues(kind, track, label).Inc()
	s.metrics.duration.WithLabelValues(kind, track, label).Observe(time.Since(t0).Seconds())
	if coalesced {
		rw.Header().Set(api.HeaderCoalesced, "true")
	}
	if res.class != "" {
		if res.class != api.ClassBad && res.class != api.ClassUnauthorized {
			log.Printf("supervisor: %s %s: %s after %d attempt(s): %s", kind, track, res.class, res.attempts, firstLine(res.errBody.Error))
		}
		writeError(rw, res)
		return
	}
	for k, v := range res.header { // shared by coalesced requests: copied
		rw.Header()[k] = append([]string(nil), v...)
	}
	rw.Header().Set(api.HeaderAttempts, strconv.Itoa(res.attempts))
	rw.Header().Set("Content-Length", strconv.Itoa(len(res.body)))
	rw.WriteHeader(http.StatusOK)
	_, _ = rw.Write(res.body)
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// Status is /v1/status.
type Status struct {
	Ready    bool          `json:"ready"`
	Reason   string        `json:"reason,omitempty"`
	Lanes    []LaneStatus  `json:"lanes"`
	Circuits []openCircuit `json:"openCircuits"`
	Flights  int           `json:"flights"`
	// FileNames says that a source may be a file's name (api.Source), not
	// only a full path: a caller sends names while it reads 1 here.
	FileNames int `json:"fileNames"`
}

// LaneStatus is one lane.
type LaneStatus struct {
	Name    string       `json:"name"`
	Slots   int          `json:"slots"`
	Queued  int          `json:"queued"`
	Reserve int          `json:"prefetchReserve"`
	Workers []SlotStatus `json:"workers"`
}

// SlotStatus is one worker process.
type SlotStatus struct {
	ID         string  `json:"id"`
	State      string  `json:"state"`
	PID        int     `json:"pid,omitempty"`
	Restarts   int     `json:"restarts"`
	UpSec      float64 `json:"upSec,omitempty"`
	Backend    string  `json:"backend,omitempty"`
	Note       string  `json:"note,omitempty"`
	FFmpeg     string  `json:"ffmpeg,omitempty"`
	RSS        int64   `json:"rss,omitempty"`
	BusySec    float64 `json:"busySec,omitempty"`
	LastSource string  `json:"lastSource,omitempty"`
}

// State is the supervisor's status.
func (s *Supervisor) State() Status {
	ready, why := s.Ready()
	st := Status{Ready: ready, Reason: why, Circuits: s.breaker.list(), FileNames: 1}
	s.mu.Lock()
	defer s.mu.Unlock()
	st.Flights = len(s.flights)
	for _, l := range s.lanes() {
		// The subtitle lane is listed only when there is one: a client asks
		// for long subtitle jobs only then.
		if l == s.sub && l.size() == 0 {
			continue
		}
		ls := LaneStatus{Name: l.name, Slots: l.size(), Queued: len(l.waiters), Reserve: l.reserve}
		for _, c := range l.children {
			w := SlotStatus{ID: c.id, State: c.state.String(), Restarts: c.restarts, LastSource: c.lastAsked}
			if c.state != stateDown {
				w.PID, w.Backend, w.Note, w.FFmpeg, w.RSS = c.pid, c.health.Backend, c.health.Note, c.health.FFmpeg, c.rss
				if !c.upSince.IsZero() {
					w.UpSec = time.Since(c.upSince).Seconds()
				}
			}
			if !c.jobStart.IsZero() {
				w.BusySec = time.Since(c.jobStart).Seconds()
			}
			ls.Workers = append(ls.Workers, w)
		}
		st.Lanes = append(st.Lanes, ls)
	}
	return st
}

func (s *Supervisor) handleStatus(rw http.ResponseWriter, _ *http.Request) {
	writeJSON(rw, http.StatusOK, s.State())
}
