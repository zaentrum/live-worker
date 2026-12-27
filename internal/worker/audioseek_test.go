package worker

import (
	"bytes"
	"context"
	"log"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asticode/go-astiav"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/client"
)

// seekRig is a worker on a folder of written files.
type seekRig struct {
	w *worker
	c *client.Client
}

func newSeekRig(t *testing.T, dir string) *seekRig {
	t.Helper()
	w, err := newWorker(Config{ID: "test", HW: "none", Roots: []string{dir}, Stall: 30 * time.Second, Deadline: 120 * time.Second,
		EncodeThreads: 2, DecodeThreads: 2})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(w.routes())
	t.Cleanup(func() {
		srv.Close()
		w.close()
	})
	return &seekRig{w: w, c: client.New(srv.URL, "", nil)}
}

// audioAt is the 6-s audio segment from start (or to the end of a file of
// seconds): its fragment, or the error it got.
func (r *seekRig) audioAt(path string, stream int, start, seconds float64) []byte {
	end := min(start+6, seconds)
	o, err := r.c.Segment(context.Background(), api.Request{Source: api.Source{Path: path}, Track: api.TrackAudio,
		Audio:      &api.Audio{Stream: stream, BitrateKbps: 128},
		Segment:    &api.Segment{Index: int(start / 6), Start: start, End: end, Last: end == seconds},
		DeadlineMs: 120000})
	if err != nil {
		return []byte("error: " + err.Error())
	}
	return o.Fragment
}

// byTrack runs fn with audio sought on its own track: the reading before this
// test's subject, which for a track the index does not list starts at the
// file's start.
func byTrack(fn func()) {
	seekByTrackOnly = true
	defer func() { seekByTrackOnly = false }()
	fn()
}

func failed(segment []byte) bool { return bytes.HasPrefix(segment, []byte("error: ")) }

var statistics = regexp.MustCompile(`Statistics: (\d+) bytes read`)

// measured runs fn on a fresh worker and returns the bytes the libraries read
// from the file (their own count, logged when a file is closed) and what the
// worker logged.
func measured(t *testing.T, dir string, fn func(r *seekRig)) (int64, string) {
	t.Helper()
	var mu sync.Mutex
	var read int64
	var logged bytes.Buffer
	r := newSeekRig(t, dir)
	astiav.SetLogCallback(func(_ astiav.Classer, _ astiav.LogLevel, _, msg string) {
		if m := statistics.FindStringSubmatch(msg); m != nil {
			n, _ := strconv.ParseInt(m[1], 10, 64)
			mu.Lock()
			read += n
			mu.Unlock()
		}
	})
	astiav.SetLogLevel(astiav.LogLevelVerbose)
	log.SetOutput(&logged)
	defer func() {
		log.SetOutput(os.Stderr)
		setupFFmpegLog("quiet")
	}()
	fn(r)
	r.w.inputs.closeAll()
	mu.Lock()
	defer mu.Unlock()
	if read == 0 {
		t.Fatal("the libraries logged no byte count")
	}
	return read, logged.String()
}

var ac3 = seekTrack{clip: "sdr.mp4"}

// The index lists the picture only: what an audio segment reads does not grow
// with its place in the file.
func TestAudioSeekReadsOnlyTheSegment(t *testing.T) {
	dir := t.TempDir()
	const seconds = 200
	path := writeSeekFile(t, dir, "long", seekSpec{seconds: seconds, picture: true, padding: 4000, audio: []seekTrack{ac3}})
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	read := map[float64]int64{}
	for _, at := range []float64{48, 96, 192} {
		n, logged := measured(t, dir, func(r *seekRig) {
			if got := r.audioAt(path, 0, at, seconds); failed(got) {
				t.Fatalf("segment at %v s: %s", at, got)
			}
		})
		read[at] = n
		t.Logf("segment at %3.0f s: %d of %d bytes read", at, n, st.Size())
		if n > 3<<20 {
			t.Errorf("segment at %v s: %d bytes read of %d, want at most 3 MiB", at, n, st.Size())
		}
		if strings.Contains(logged, "from its start") {
			t.Errorf("segment at %v s: %s", at, logged)
		}
	}
	if d := read[192] - read[48]; d > 256<<10 {
		t.Errorf("%d bytes more are read at 192 s than at 48 s", d)
	}
}

// Every way to the audio gives the samples a read on the audio's own track
// gives: at the start, in the middle, across a border and at the end.
func TestAudioSeekSamples(t *testing.T) {
	const seconds = 200
	with := func(tr seekTrack) seekSpec {
		return seekSpec{seconds: seconds, picture: true, padding: 1000, audio: []seekTrack{tr}}
	}
	edit := func(s seekSpec, f func(*seekSpec)) seekSpec { f(&s); return s }
	for _, c := range []struct {
		name   string
		spec   seekSpec
		stream int
		// fromStart: the log says the file is read from its start, for some
		// segment far into it or for none.
		fromStart bool
		// most is the most the segment near the end may read, as a share of
		// the file (0: not looked at).
		most float64
		// silent: places before the audio starts, where reading by the
		// track on a fresh worker fails, but not on one that has read further
		// into the file; this gives that one's silence.
		silent []float64
	}{
		{name: "index of the picture", spec: with(ac3), most: 0.15},
		{name: "keyframes 12 s apart", spec: edit(with(ac3), func(s *seekSpec) { s.keyEvery = 6 }), most: 0.2},
		{name: "audio 7 s before its picture", spec: with(seekTrack{clip: "sdr.mp4", ahead: 7}), most: 0.2},
		{name: "audio 25 s before its picture", spec: with(seekTrack{clip: "sdr.mp4", ahead: 25}), most: 0.3},
		{name: "audio 10 s after its picture", spec: with(seekTrack{clip: "sdr.mp4", ahead: -10}), most: 0.2},
		{name: "laced", spec: with(seekTrack{clip: "sdr.mp4", lace: 8}), most: 0.15},
		{name: "44.1 kHz", spec: with(seekTrack{clip: "tone44.m4a"}), most: 0.15},
		{name: "44.1 kHz laced before its picture", spec: with(seekTrack{clip: "tone44.m4a", lace: 8, ahead: 7}), most: 0.2},
		{name: "second audio track, cover picture", stream: 1, most: 0.2,
			spec: edit(with(ac3), func(s *seekSpec) {
				s.cover = true
				s.audio = append(s.audio, seekTrack{clip: "tone44.m4a", ahead: 1})
			})},
		{name: "index of the audio too", spec: with(seekTrack{clip: "sdr.mp4", listed: true}), most: 0.15},
		{name: "index of the audio too, 44.1 kHz", spec: with(seekTrack{clip: "tone44.m4a", listed: true}), most: 0.15},
		{name: "no index", spec: edit(with(ac3), func(s *seekSpec) { s.noIndex = true }), fromStart: true},
		{name: "no picture", spec: edit(with(seekTrack{clip: "sdr.mp4", listed: true}), func(s *seekSpec) { s.picture = false }), most: 0.3},
		{name: "no picture, no index", spec: edit(with(ac3), func(s *seekSpec) { s.picture, s.noIndex = false, true }), fromStart: true},
		// Audio that starts past the probed start of the file: silence up to
		// there, the first segment included.
		{name: "audio starts at 30 s", spec: with(seekTrack{clip: "sdr.mp4", from: 30}), silent: []float64{0, 6}},
		{name: "audio starts at 60 s, listed", spec: with(seekTrack{clip: "sdr.mp4", from: 60, listed: true}), silent: []float64{0, 6}},
		{name: "audio starts late", spec: with(seekTrack{clip: "sdr.mp4", from: 110}), fromStart: true,
			silent: []float64{0, 6, 96, 102}},
		{name: "audio starts late, no index", spec: edit(with(seekTrack{clip: "sdr.mp4", from: 110}), func(s *seekSpec) { s.noIndex = true }),
			fromStart: true, silent: []float64{0, 6, 96, 102}},
		{name: "audio ends early", spec: with(seekTrack{clip: "sdr.mp4", to: 100})},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeSeekFile(t, dir, "f", c.spec)
			st, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			said := false
			for _, at := range []float64{0, 6, 96, 102, 186, 198} {
				var got, want []byte
				n, logged := measured(t, dir, func(r *seekRig) { got = r.audioAt(path, c.stream, at, seconds) })
				byTrack(func() {
					ref := newSeekRig(t, dir)
					if slices.Contains(c.silent, at) {
						ref.audioAt(path, c.stream, 186, seconds)
					}
					want = ref.audioAt(path, c.stream, at, seconds)
				})
				if !bytes.Equal(got, want) {
					t.Errorf("segment at %v s differs from the one read on the audio's track (%d and %d bytes)", at, len(got), len(want))
				}
				if failed(got) {
					t.Errorf("segment at %v s: %.200s", at, got)
				}
				said = said || (at >= 96 && strings.Contains(logged, "from its start"))
				if at == 186 && c.most > 0 && float64(n) > c.most*float64(st.Size()) {
					t.Errorf("segment at %v s: %d of %d bytes read, want at most %v of the file", at, n, st.Size(), c.most)
				}
			}
			if said != c.fromStart {
				t.Errorf("the log says the file is read from its start: %v, want %v", said, c.fromStart)
			}
		})
	}
}

// A track that holds no audio at all is not silence: every segment of it fails.
func TestAudioSeekOfATrackWithoutSound(t *testing.T) {
	dir := t.TempDir()
	path := writeSeekFile(t, dir, "f", seekSpec{seconds: 120, picture: true, padding: 1000,
		audio: []seekTrack{{clip: "sdr.mp4", from: 1000}}})
	r := newSeekRig(t, dir)
	for _, at := range []float64{0, 96, 0} {
		if got := r.audioAt(path, 0, at, 120); !failed(got) {
			t.Errorf("segment at %v s: %d bytes, want an error", at, len(got))
		}
	}
}

// A pooled input serves job after job, in any order: what an earlier job
// read, held or looked up changes no later segment, a video one included. Two
// workers run the same jobs, one seeking the audio on its own track: a reused
// decoder carries state from job to job (AC-3's overlap and dither, AAC's
// noise), so a pooled worker's samples are compared with a pooled worker's.
func TestAudioSeekOnAPooledInput(t *testing.T) {
	const seconds = 200
	for _, c := range []struct {
		name string
		tr   seekTrack
		// video: compare a video segment too. With 25 s of audio before the
		// first picture the probe does not reach the picture, and a video job
		// on such a file does not repeat its own bytes, audio jobs or none.
		video bool
	}{
		{"index of the picture", ac3, true},
		{"audio before its picture", seekTrack{clip: "tone44.m4a", ahead: 25}, false},
		{"audio starts late", seekTrack{clip: "sdr.mp4", from: 110}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeSeekFile(t, dir, "f", seekSpec{seconds: seconds, picture: true, audio: []seekTrack{c.tr}})
			r, ref := newSeekRig(t, dir), newSeekRig(t, dir)
			for _, at := range []float64{150, 6, 96, 102, 0, 192, 48, 150} {
				got := r.audioAt(path, 0, at, seconds)
				var want []byte
				byTrack(func() { want = ref.audioAt(path, 0, at, seconds) })
				if !bytes.Equal(got, want) {
					t.Errorf("segment at %v s on the pooled input differs: %.100s / %.100s", at, got, want)
				}
				if len(r.w.inputs.idle[path]) != 1 && !failed(got) {
					t.Errorf("after the segment at %v s the pool holds %d inputs", at, len(r.w.inputs.idle[path]))
				}
			}
			if !c.video {
				return
			}
			video := videoReq(api.Source{Path: path}, 256, 144, 300, grid(96, 102, 16))
			got, err := r.c.Segment(context.Background(), video)
			if err != nil {
				t.Fatal(err)
			}
			want, err := ref.c.Segment(context.Background(), video)
			if err != nil {
				t.Fatal(err)
			}
			fresh, err := newSeekRig(t, dir).c.Segment(context.Background(), video)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Fragment, want.Fragment) || !bytes.Equal(got.Fragment, fresh.Fragment) {
				t.Errorf("a video segment after the audio ones: as after reads by track %v, as on a fresh worker %v",
					bytes.Equal(got.Fragment, want.Fragment), bytes.Equal(got.Fragment, fresh.Fragment))
			}
		})
	}
}
