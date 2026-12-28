package supervisor

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/client"
)

// twoRoots is a supervisor over the harness's media root and another.
func twoRoots(t *testing.T, further string) *harness {
	t.Helper()
	return start(t, 1, 1, func(c *Config) {
		c.MediaRoots = append(c.MediaRoots, further)
		c.RootsLook = 50 * time.Millisecond
	})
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

// A root that stops answering under a job: the job is refused, and the worker
// process that waits for the storage is killed and started again. A subtitle
// job, which has no limit of its own per attempt, too.
func TestARootThatStopsAnsweringUnderAJob(t *testing.T) {
	for name, tc := range map[string]struct {
		lane string
		run  func(*harness, string) error
	}{"segment": {laneGPU, segment}, "subtitle": {laneCPU, subtitles}} {
		t.Run(name, func(t *testing.T) {
			far := t.TempDir()
			h := twoRoots(t, far)
			film := writeSource(t, far, "stuck.mkv")
			h.s.roots.SetLimit(200 * time.Millisecond)
			failed := make(chan error, 1)
			go func() { failed <- tc.run(h, film) }()
			waitState(t, h.s, stateBusy, 1)
			t0 := time.Now()
			hang(t, h.s, far)
			select {
			case err := <-failed:
				isAway(t, name, err)
			case <-time.After(10 * time.Second):
				t.Fatal("the job waits for the root")
			}
			if d := time.Since(t0); d > 3*time.Second {
				t.Errorf("given up after %v", d)
			}
			waitRestart(t, h.s, tc.lane, "drain")
			waitAllUp(t, h.s)
			if err := segment(h, h.file(t, "a.mkv")); err != nil {
				t.Errorf("the other root: %v", err)
			}
		})
	}
}

// A job on a root that answers is let go on however long it takes.
func TestASlowJobOnARootThatAnswersGoesOn(t *testing.T) {
	h := start(t, 1, 0, nil)
	h.s.roots.SetLimit(200 * time.Millisecond)
	if err := segment(h, h.file(t, "slow.mkv")); err != nil {
		t.Error(err)
	}
}
