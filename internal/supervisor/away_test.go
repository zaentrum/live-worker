package supervisor

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/client"
)

// twoRoots is a supervisor over the harness's media root and another.
func twoRoots(t *testing.T, further string, tweak ...func(*Config)) *harness {
	t.Helper()
	return start(t, 1, 1, func(c *Config) {
		c.MediaRoots = append(c.MediaRoots, further)
		c.RootsLook = 50 * time.Millisecond
		for _, f := range tweak {
			f(c)
		}
	})
}

// short gives jobs on a fake that never returns a short end.
func short(c *Config) {
	c.Deadline, c.AttemptTimeout, c.SubtitleDeadline = 1500*time.Millisecond, 500*time.Millisecond, time.Second
	c.KillGrace = 100 * time.Millisecond
}

func isAway(t *testing.T, what string, err error) {
	t.Helper()
	var e *client.Error
	if !asError(err, &e) || e.Class() != api.ClassStorage || e.Status != http.StatusServiceUnavailable ||
		e.Body.Error != "storage-away" {
		t.Errorf("%s: %v, want 503 storage-away", what, err)
	}
}

// hang makes every call of the supervisor's under root wait until the
// returned answer.
func hang(t *testing.T, s *Supervisor, root string) (answer func()) {
	t.Helper()
	held := make(chan struct{})
	var once sync.Once
	answer = func() { once.Do(func() { close(held) }) }
	t.Cleanup(answer)
	s.roots.SetBefore(func(path string) {
		if strings.HasPrefix(path, root) {
			<-held
		}
	})
	return answer
}

// calls counts the supervisor's calls on the storage from here on.
func calls(s *Supervisor) *atomic.Int32 {
	n := new(atomic.Int32)
	s.roots.SetBefore(func(string) { n.Add(1) })
	return n
}

func subtitles(h *harness, path string) error {
	_, err := h.c.Subtitle(context.Background(), api.SubtitleRequest{Source: api.Source{Path: path}})
	return err
}

func segment(h *harness, path string) error {
	_, err := h.c.Segment(context.Background(), seg(path, 0))
	return err
}

func writeSource(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// kinds are a job of each kind, and the calls on the storage a check of one
// root and of several makes.
func kinds(h *harness, film string) map[string]func() error {
	return map[string]func() error{
		"segment": func() error { return segment(h, film) },
		"init": func() error {
			_, err := h.c.Init(context.Background(), seg(film, 0))
			return err
		},
		"subtitle": func() error { return subtitles(h, film) },
	}
}

// With one root a request costs the storage what it did before there could be
// several: a name resolved and a stat, before a job, during it and after it.
func TestOneRootCostsNoCallMore(t *testing.T) {
	h := start(t, 1, 1, nil)
	film := h.file(t, "a.mkv")
	n := calls(h.s)
	count := func(what string, run func() error, class string) {
		t.Helper()
		n.Store(0)
		if err := run(); client.ClassOf(err) != class {
			t.Errorf("%s: %v", what, err)
		}
		if got := n.Load(); got != 2 {
			t.Errorf("%s: %d calls on the storage, want 2", what, got)
		}
	}
	for what, run := range kinds(h, film) {
		count(what, run, "")
	}
	slow := h.file(t, "slow.mkv")
	count("a job over 1 s", func() error { return segment(h, slow) }, "")
	count("a job that fails", func() error { return segment(h, h.file(t, "bad.mkv")) }, api.ClassSource)
}

// With several roots a check also opens the file, and a job that fails has its
// root asked once more. A refusal for want of a slot does not.
func TestSeveralRootsAreAskedBeforeAJobAndAfterAFailedOne(t *testing.T) {
	h := twoRoots(t, t.TempDir(), func(c *Config) { c.PrefetchReserve = 0 })
	film := h.file(t, "a.mkv")
	n := calls(h.s)
	count := func(what string, run func() error, class string, want int32) {
		t.Helper()
		n.Store(0)
		if err := run(); client.ClassOf(err) != class {
			t.Errorf("%s: %v", what, err)
		}
		if got := n.Load(); got != want {
			t.Errorf("%s: %d calls on the storage, want %d", what, got, want)
		}
	}
	for what, run := range kinds(h, film) {
		count(what, run, "", 3)
	}
	count("a job over 1 s", func() error {
		_, err := h.c.Subtitle(context.Background(), api.SubtitleRequest{Source: api.Source{Path: h.file(t, "slow.mkv")}})
		return err
	}, "", 3)
	count("a job that fails", func() error { return segment(h, h.file(t, "bad.mkv")) }, api.ClassSource, 6)

	done := make(chan error, 1)
	slow := h.file(t, "slow-b.mkv")
	go func() { done <- segment(h, slow) }()
	waitState(t, h.s, stateBusy, 1)
	pre := seg(film, 7)
	pre.Priority = api.PriorityPrefetch
	count("a prefetch with no slot", func() error {
		_, err := h.c.Segment(context.Background(), pre)
		return err
	}, api.ClassBusy, 3)
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// A job whose caller left fails for nobody: its root is not asked, and the next
// to want the same segment waits for no such question.
func TestAJobNobodyWaitsForAsksNothing(t *testing.T) {
	h := twoRoots(t, t.TempDir())
	film := h.file(t, "stuck.mkv")
	n := calls(h.s)
	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		_, _ = h.c.Segment(ctx, seg(film, 0))
	}()
	waitState(t, h.s, stateBusy, 1)
	cancel()
	<-gone
	for end := time.Now().Add(5 * time.Second); h.s.State().Flights > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the job does not end")
		}
	}
	if got := n.Load(); got != 3 {
		t.Errorf("%d calls on the storage, want the 3 of the check before the job", got)
	}
}

// With one root the job's time begins when the check is over, however long it
// took; with several the check is part of it.
func TestTheCheckAndTheDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		roots []string
		class string
	}{"one root": {nil, ""}, "several": {[]string{t.TempDir()}, api.ClassDeadline}} {
		t.Run(name, func(t *testing.T) {
			h := start(t, 1, 0, func(c *Config) { c.MediaRoots = append(c.MediaRoots, tc.roots...) })
			film := h.file(t, "a.mkv")
			var once sync.Once
			h.s.roots.SetBefore(func(string) { once.Do(func() { time.Sleep(600 * time.Millisecond) }) })
			req := seg(film, 0)
			req.DeadlineMs = 500
			if _, err := h.c.Segment(context.Background(), req); client.ClassOf(err) != tc.class {
				t.Errorf("%v, want %q", err, tc.class)
			}
		})
	}
}

// The supervisor starts with a root missing, serves the other's sources, and
// finds the missing one by looking.
func TestAMissingRootIsStartedWithoutAndFound(t *testing.T) {
	later := filepath.Join(t.TempDir(), "later")
	h := twoRoots(t, later)
	film := filepath.Join(later, "a.mkv")
	isAway(t, "a segment", segment(h, film))
	isAway(t, "a subtitle", subtitles(h, film))
	if err := segment(h, h.file(t, "a.mkv")); err != nil {
		t.Errorf("the other root: %v", err)
	}
	if err := os.Mkdir(later, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSource(t, later, "a.mkv")
	for end := time.Now().Add(5 * time.Second); len(h.s.roots.Missing()) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not looked for")
		}
	}
	if err := segment(h, film); err != nil {
		t.Errorf("after it came: %v", err)
	}
}

// The roots are looked for before anything is asked: those there are known,
// and one that is a file stops the start.
func TestTheRootsAreLookedForAtTheStart(t *testing.T) {
	media, further := t.TempDir(), t.TempDir()
	cfg := Config{MediaRoots: []string{media, further}, GPUSlots: 1}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.roots.List(); len(got) != 2 {
		t.Errorf("found %q", got)
	}
	cfg.MediaRoots = []string{media, writeSource(t, further, "a.mkv")}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "is no folder") {
		t.Errorf("a root that is a file: %v", err)
	}
}

// A root that hangs before a job: the job is refused, no worker process is
// asked, the other root's sources are served, and it works again once the root
// answers, with no circuit opened for it.
func TestAHungRootBeforeAJob(t *testing.T) {
	far := t.TempDir()
	h := twoRoots(t, far)
	film := writeSource(t, far, "a.mkv")
	h.s.roots.SetLimit(100 * time.Millisecond)
	answer := hang(t, h.s, far)
	before := h.attempts(laneGPU, "ok")
	for range 4 {
		isAway(t, "a segment", segment(h, film))
	}
	isAway(t, "a subtitle", subtitles(h, film))
	if n := h.attempts(laneGPU, "ok"); n != before {
		t.Error("a worker process was asked")
	}
	if err := segment(h, h.file(t, "a.mkv")); err != nil {
		t.Errorf("the other root: %v", err)
	}
	if ok, why := h.s.Ready(); !ok {
		t.Errorf("not ready: %s", why)
	}
	answer()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		err := segment(h, film)
		if err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("after it answered: %v", err)
		}
	}
}

// The check is waited for no longer than the request: past that it is a
// deadline, which says nothing about the root.
func TestTheCheckIsWithinTheDeadline(t *testing.T) {
	far := t.TempDir()
	h := twoRoots(t, far)
	film := writeSource(t, far, "a.mkv")
	hang(t, h.s, far)
	req := seg(film, 0)
	req.DeadlineMs = 300
	t0 := time.Now()
	_, err := h.c.Segment(context.Background(), req)
	if client.ClassOf(err) != api.ClassDeadline || time.Since(t0) > 3*time.Second {
		t.Errorf("after %v: %v", time.Since(t0), err)
	}
}

// With every place of a root taken, a request that gets none in its time is
// answered busy, to be asked again.
func TestNoPlaceInTimeIsBusy(t *testing.T) {
	far := t.TempDir()
	h := twoRoots(t, far)
	film := writeSource(t, far, "a.mkv")
	h.s.roots.SetLimit(3 * time.Second)
	var taken atomic.Int32
	held := make(chan struct{})
	h.s.roots.SetBefore(func(path string) {
		if strings.HasPrefix(path, far) {
			taken.Add(1)
			<-held
		}
	})
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = segment(h, film)
		}()
	}
	defer wg.Wait()
	defer close(held)
	for end := time.Now().Add(5 * time.Second); taken.Load() < 16; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the places were not taken")
		}
	}
	req := seg(film, 1)
	req.DeadlineMs = 300
	_, err := h.c.Segment(context.Background(), req)
	var e *client.Error
	if !asError(err, &e) || e.Class() != api.ClassBusy || e.Status != http.StatusServiceUnavailable || e.RetryAfter <= 0 {
		t.Errorf("%v, want 503 busy", err)
	}
}

// A root that stops answering under a job: the job ends as any job does, by its
// own time, and is then answered storage-away, a subtitle job's too.
func TestARootThatStopsAnsweringUnderAJob(t *testing.T) {
	for name, run := range map[string]func(*harness, string) error{"segment": segment, "subtitle": subtitles} {
		t.Run(name, func(t *testing.T) {
			far := t.TempDir()
			h := twoRoots(t, far, short)
			film := writeSource(t, far, "stuck.mkv")
			h.s.roots.SetLimit(200 * time.Millisecond)
			failed := make(chan error, 1)
			go func() { failed <- run(h, film) }()
			waitState(t, h.s, stateBusy, 1)
			hang(t, h.s, far)
			select {
			case err := <-failed:
				isAway(t, name, err)
			case <-time.After(10 * time.Second):
				t.Fatal("the job does not end")
			}
			if n := h.s.breaker.openCount(); n != 0 {
				t.Errorf("%d circuits", n)
			}
		})
	}
}

// Slow is not away: a job under way is ended by nothing but itself. What it
// made is answered though its root has stopped answering since.
func TestAGoodResultIsNeverThrownAway(t *testing.T) {
	for name, run := range map[string]func(*harness, string) error{"segment": segment, "subtitle": subtitles} {
		t.Run(name, func(t *testing.T) {
			far := t.TempDir()
			h := twoRoots(t, far)
			film := writeSource(t, far, "slow.mkv")
			h.s.roots.SetLimit(200 * time.Millisecond)
			done := make(chan error, 1)
			go func() { done <- run(h, film) }()
			waitState(t, h.s, stateBusy, 1)
			hang(t, h.s, far)
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
}

// A file that is renamed under a job that then fails is no storage-away: its
// root answers.
func TestARenamedFileUnderAJobIsNoStorageAway(t *testing.T) {
	far := t.TempDir()
	h := twoRoots(t, far, short)
	film := writeSource(t, far, "stuck.mkv")
	failed := make(chan error, 1)
	go func() { failed <- segment(h, film) }()
	waitState(t, h.s, stateBusy, 1)
	if err := os.Rename(film, film+".old"); err != nil {
		t.Fatal(err)
	}
	if err := <-failed; client.ClassOf(err) != api.ClassDeadline {
		t.Errorf("%v, want the deadline", err)
	}
}
