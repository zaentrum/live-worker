package supervisor

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// unkillable stands in processes that no signal ends, as one stuck in the
// kernel is; end ends those signalled so far.
func unkillable(t *testing.T, s *Supervisor) (end func()) {
	t.Helper()
	var mu sync.Mutex
	var seen []*os.Process
	s.mu.Lock()
	s.signal = func(p *os.Process, _ syscall.Signal) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, p)
	}
	s.mu.Unlock()
	end = func() {
		mu.Lock()
		defer mu.Unlock()
		for _, p := range seen {
			signalProcess(p, syscall.SIGKILL)
		}
		seen = nil
	}
	// Before the supervisor is stopped, which the harness does.
	t.Cleanup(func() {
		s.mu.Lock()
		s.signal = signalProcess
		s.mu.Unlock()
		end()
	})
	return end
}

func waitStuck(t *testing.T, s *Supervisor, n int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); s.leftBehind() != n; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d left behind, want %d", s.leftBehind(), n)
		}
	}
}

func readyz(t *testing.T, h *harness) (int, string) {
	t.Helper()
	res, err := http.Get(h.url + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, strings.TrimSpace(string(b))
}

// patient tries a job once and waits for it as long as the harness does; one
// ends it soon.
func patient(c *Config) {
	c.Attempts, c.KillWait, c.KillGrace = 1, 200*time.Millisecond, 100*time.Millisecond
}

func one(c *Config) {
	patient(c)
	c.Deadline, c.AttemptTimeout = 1500*time.Millisecond, 500*time.Millisecond
}

// A process that its kill does not end has its slot given up after KillWait
// and another started in its place, while there are no more such than slots.
func TestAProcessThatDoesNotEndIsLeftBehind(t *testing.T) {
	h := start(t, 1, 0, one)
	end := unkillable(t, h.s)
	film := h.file(t, "a.mkv")
	_ = segment(h, h.file(t, "stuck.mkv"))
	waitStuck(t, h.s, 1)
	waitAllUp(t, h.s)
	if err := segment(h, film); err != nil {
		t.Errorf("on the new process: %v", err)
	}
	if code, body := readyz(t, h); code != 200 || body != `{"ready":true,"stuck":1}` {
		t.Errorf("readyz %d %s", code, body)
	}

	_ = segment(h, h.file(t, "stuck-again.mkv"))
	waitStuck(t, h.s, 2)
	time.Sleep(500 * time.Millisecond)
	if code, body := readyz(t, h); code != 503 || body != `{"ready":false,"reason":"no gpu slot up (of 1)","stuck":2}` {
		t.Errorf("more left behind than slots: readyz %d %s", code, body)
	}

	// They end after all, and the slot has a process again.
	end()
	waitStuck(t, h.s, 0)
	waitAllUp(t, h.s)
	if code, body := readyz(t, h); code != 200 || body != `{"ready":true}` {
		t.Errorf("readyz %d %s", code, body)
	}
}

// The attempt that waited on a process left behind ends later: it says nothing
// about the job of the process that took its place.
func TestALeftBehindAttemptLeavesTheNewProcessAlone(t *testing.T) {
	h := start(t, 1, 0, patient)
	unkillable(t, h.s)
	req := seg(h.file(t, "stuck.mkv"), 0)
	req.DeadlineMs = 2000
	first := make(chan error, 1)
	go func() {
		_, err := h.c.Segment(context.Background(), req)
		first <- err
	}()
	waitState(t, h.s, stateBusy, 1)
	h.s.all[0].kill("rss: a test") // as the memory limit does, under a job
	waitStuck(t, h.s, 1)
	waitAllUp(t, h.s)
	// Under way while the first attempt ends.
	if _, err := h.c.Segment(context.Background(), seg(h.file(t, "slow.mkv"), 0)); err != nil {
		t.Errorf("the job of the new process: %v", err)
	}
	<-first
	if n := h.s.leftBehind(); n != 1 {
		t.Errorf("%d left behind, want 1", n)
	}
}

// Stop does not wait for a process that does not end.
func TestStopDoesNotWaitForAProcessThatDoesNotEnd(t *testing.T) {
	h := start(t, 1, 0, patient)
	unkillable(t, h.s)
	stuck := h.file(t, "stuck.mkv")
	failed := make(chan struct{})
	go func() {
		defer close(failed)
		_, _ = h.c.Segment(context.Background(), seg(stuck, 0))
	}()
	waitState(t, h.s, stateBusy, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.s.Stop()
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Stop waits for it")
	}
	<-failed
}
