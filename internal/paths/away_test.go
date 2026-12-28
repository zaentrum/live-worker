package paths

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A media root whose server is away keeps every call on it waiting; mounts
// stands one in: from hang on, each call under a root waits until answer.
type mounts struct {
	calls atomic.Int32 // calls that found their root hung

	mu   sync.Mutex
	hung map[string]chan struct{}
}

func standIn(t *testing.T, r *Roots, limit time.Duration) *mounts {
	t.Helper()
	m := &mounts{hung: map[string]chan struct{}{}}
	r.SetLimit(limit)
	r.SetBefore(func(path string) {
		m.mu.Lock()
		var held chan struct{}
		for root, c := range m.hung {
			if strings.HasPrefix(path, root) {
				held = c
			}
		}
		m.mu.Unlock()
		if held != nil {
			m.calls.Add(1)
			<-held
		}
	})
	t.Cleanup(m.answer)
	return m
}

func (m *mounts) hang(root string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hung[root] = make(chan struct{})
}

func (m *mounts) answer() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for root, c := range m.hung {
		close(c)
		delete(m.hung, root)
	}
}

// folder is a resolved folder of its own with a file in it.
func folder(t *testing.T) (dir, file string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir, write(t, filepath.Join(dir, "a.mkv"))
}

func write(t *testing.T, path string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func link(t *testing.T, to, name string) string {
	t.Helper()
	if err := os.Symlink(to, name); err != nil {
		t.Fatal(err)
	}
	return name
}

// soon runs f and fails the test unless it returns in time.
func soon(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: waits for the root", what)
	}
}

func named(t *testing.T, roots ...string) *Roots {
	t.Helper()
	r, err := New(roots)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// looked is named, with every root looked for.
func looked(t *testing.T, roots ...string) *Roots {
	t.Helper()
	r := named(t, roots...)
	if err := r.Look(); err != nil {
		t.Fatal(err)
	}
	return r
}

func check(r *Roots, p string) (string, error) { return r.Check(context.Background(), p) }

// opens counts the files r's checks open, in n.
func opens(r *Roots, n *atomic.Int32) {
	r.open = func(p string) (*os.File, error) {
		n.Add(1)
		return os.Open(p)
	}
}

// One root is asked as ever: it has to be there at the start, a check is a
// name resolved and a stat, nothing is opened, no call has a limit or a place
// to wait for, and no file of it is ever called away.
func TestOneRootIsAskedAsEver(t *testing.T) {
	media, film := folder(t)
	if _, err := New([]string{filepath.Join(media, "later")}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a root that is not there: %v", err)
	}
	if _, err := New([]string{film}); err == nil || !strings.Contains(err.Error(), "is no folder") {
		t.Errorf("a root that is a file: %v", err)
	}
	r := named(t, media)
	var calls, opened atomic.Int32
	opens(r, &opened)
	r.SetBefore(func(string) { calls.Add(1) })
	if got, err := check(r, film); err != nil || got != film {
		t.Fatalf("%q %v", got, err)
	}
	if n := calls.Load(); n != 2 || opened.Load() != 0 {
		t.Errorf("a check: %d calls and %d opens, want 2 and 0", n, opened.Load())
	}
	// Calls far slower than the limit, more at once than the places of a root.
	r.SetLimit(10 * time.Millisecond)
	r.SetBefore(func(string) { time.Sleep(50 * time.Millisecond) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var wg sync.WaitGroup
	for range 3 * mostHeld {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := r.Check(ctx, film); err != nil || got != film {
				t.Errorf("slow: %q %v", got, err)
			}
		}()
	}
	wg.Wait()
	r.SetBefore(func(string) { calls.Add(1) })
	calls.Store(0)
	if r.Away(film) || calls.Load() != 0 {
		t.Errorf("asked whether it is away: %d calls", calls.Load())
	}
	if err := os.RemoveAll(media); err != nil {
		t.Fatal(err)
	}
	if _, err := check(r, film); !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrAway) {
		t.Errorf("gone: %v, want missing", err)
	}
}

// With several roots a check also opens the file: a stat can be answered from
// what the client keeps while the server is away.
func TestACheckOfSeveralRootsOpensTheFile(t *testing.T) {
	media, film := folder(t)
	other, _ := folder(t)
	r := looked(t, media, other)
	var calls, opened atomic.Int32
	opens(r, &opened)
	r.SetBefore(func(string) { calls.Add(1) })
	if got, err := check(r, film); err != nil || got != film {
		t.Fatalf("%q %v", got, err)
	}
	if calls.Load() != 3 || opened.Load() != 1 {
		t.Errorf("a check: %d calls and %d opens, want 3 and 1", calls.Load(), opened.Load())
	}
}

func TestAnOpenThatHangsIsGivenUp(t *testing.T) {
	media, film := folder(t)
	other, _ := folder(t)
	r := looked(t, media, other)
	r.SetLimit(100 * time.Millisecond)
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	r.open = func(p string) (*os.File, error) {
		<-held
		return os.Open(p)
	}
	soon(t, "the check", func() {
		if _, err := check(r, film); !errors.Is(err, ErrAway) {
			t.Errorf("an open that hangs: %v", err)
		}
	})
}

// A root that is not there is started without: its files are away, another
// root's are read, and it is found once it is there.
func TestARootThatIsNotThereIsFoundWhenItComes(t *testing.T) {
	media, film := folder(t)
	base, _ := folder(t)
	missing := filepath.Join(base, "later")
	r := looked(t, media, missing)
	if got := r.Missing(); len(got) != 1 || got[0] != missing {
		t.Fatalf("missing %q", got)
	}
	if got, err := check(r, film); err != nil || got != film {
		t.Errorf("the other root: %q %v", got, err)
	}
	later := filepath.Join(missing, "b.mkv")
	if _, err := check(r, later); !errors.Is(err, ErrAway) || errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file of the missing root: %v, want away", err)
	}
	if err := os.Mkdir(missing, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, later)
	if err := r.Look(); err != nil || len(r.Missing()) != 0 {
		t.Fatalf("looked again: %v, missing %q", err, r.Missing())
	}
	if got, err := check(r, later); err != nil || got != later {
		t.Errorf("after it came: %q %v", got, err)
	}
	// And it goes away again: its files are not called missing.
	if err := os.RemoveAll(missing); err != nil {
		t.Fatal(err)
	}
	if _, err := check(r, later); !errors.Is(err, ErrAway) {
		t.Errorf("gone again: %v, want away", err)
	}
}

// An empty root, or one that holds another storage's mark, is there: a file it
// does not have is missing, as ever.
func TestAnEmptyOrOtherRootIsThere(t *testing.T) {
	media, _ := folder(t)
	empty, other := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(other, ".storage.json"), []byte(`{"storage":"another"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	r := named(t, media, empty, other)
	for _, root := range []string{empty, other} {
		if _, err := check(r, filepath.Join(root, "a.mkv")); !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrAway) {
			t.Errorf("%s: %v, want missing", root, err)
		}
	}
}

// A root that stops answering is given up after the limit, holds no more than
// mostHeld calls, keeps nothing from another root and comes back.
func TestAHungRootIsGivenUpAndComesBack(t *testing.T) {
	media, film := folder(t)
	far, away := folder(t)
	r := looked(t, media, far)
	m := standIn(t, r, 100*time.Millisecond)
	m.hang(far)
	var wg sync.WaitGroup
	for range mostHeld {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := check(r, away); !errors.Is(err, ErrAway) {
				t.Errorf("hung: %v", err)
			}
		}()
	}
	soon(t, "the other root", func() {
		if got, err := check(r, film); err != nil || got != film {
			t.Errorf("the other root: %q %v", got, err)
		}
	})
	soon(t, "the calls", wg.Wait)
	// With all of them out, the next is refused at once, asking nothing.
	r.SetLimit(time.Minute)
	soon(t, "one more", func() {
		if _, err := check(r, away); !errors.Is(err, ErrAway) {
			t.Errorf("one more: %v", err)
		}
	})
	if n := m.calls.Load(); n != mostHeld {
		t.Errorf("%d calls on the hung root, want %d", n, mostHeld)
	}
	r.SetLimit(100 * time.Millisecond)
	m.answer()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		got, err := check(r, away)
		if err == nil && got == away {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("did not come back: %q %v", got, err)
		}
	}
}

// A root whose calls all answer within the limit is never away, however many
// wait for one of its places: the limit of a call begins when it has one.
func TestWaitingForAPlaceIsNoPartOfTheLimit(t *testing.T) {
	media, film := folder(t)
	other, _ := folder(t)
	r := looked(t, media, other)
	const limit = time.Second
	r.SetLimit(limit)
	r.SetBefore(func(string) { time.Sleep(limit * 2 / 15) }) // three calls a check: 0.4 of the limit
	var wg sync.WaitGroup
	for range 3 * mostHeld {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := check(r, film); err != nil {
				t.Errorf("slow: %v", err)
			}
		}()
	}
	wg.Wait()
}

// One who gets no place in time is told so, which says nothing about the root:
// within the limit, or the request's own time.
func TestNoPlaceInTimeIsBusyNotAway(t *testing.T) {
	media, _ := folder(t)
	far, away := folder(t)
	r := looked(t, media, far)
	m := standIn(t, r, time.Minute)
	m.hang(far)
	var wg sync.WaitGroup
	for range mostHeld {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = check(r, away)
		}()
	}
	for end := time.Now().Add(5 * time.Second); m.calls.Load() < mostHeld; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the places were not taken")
		}
	}
	busy := func(what string, ctx context.Context) {
		soon(t, what, func() {
			if _, err := r.Check(ctx, away); !errors.Is(err, ErrBusy) || errors.Is(err, ErrAway) {
				t.Errorf("%s: %v, want busy", what, err)
			}
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	busy("within the request's time", ctx)
	r.SetLimit(50 * time.Millisecond)
	busy("within the limit", context.Background())
	m.answer()
	wg.Wait()
}

// The second look at a root, for a file it does not have, waits for a place as
// every call does, and getting none is no proof either.
func TestAMissingFileOfABusyRootIsNotAway(t *testing.T) {
	media, _ := folder(t)
	far, _ := folder(t)
	r := looked(t, media, far)
	r.SetLimit(100 * time.Millisecond)
	o := r.owner(filepath.Join(far, "b.mkv"))
	var once sync.Once
	r.SetBefore(func(string) {
		// The other places are taken during the first call, and its own the
		// moment it is free.
		once.Do(func() {
			for range mostHeld {
				go func() { o.slots <- struct{}{} }()
			}
			for len(o.slots) < mostHeld {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(10 * time.Millisecond)
		})
	})
	if _, err := check(r, filepath.Join(far, "b.mkv")); !errors.Is(err, ErrBusy) || errors.Is(err, ErrAway) {
		t.Errorf("%v, want busy", err)
	}
}

// A check waits no longer than its request: the call it leaves is counted
// against the root all the same once it is past the limit.
func TestACheckEndsWithItsRequest(t *testing.T) {
	media, _ := folder(t)
	far, away := folder(t)
	r := looked(t, media, far)
	m := standIn(t, r, 200*time.Millisecond)
	m.hang(far)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for range mostHeld {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.Check(ctx, away); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrAway) {
				t.Errorf("%v", err)
			}
		}()
	}
	soon(t, "the checks", wg.Wait)
	time.Sleep(300 * time.Millisecond)
	r.SetLimit(time.Minute)
	soon(t, "one more", func() {
		if _, err := check(r, away); !errors.Is(err, ErrAway) {
			t.Errorf("one more: %v", err)
		}
	})

	// The same for the look at a root that was never there.
	r = named(t, media, far)
	m = standIn(t, r, time.Minute)
	m.hang(far)
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	soon(t, "the look", func() {
		if _, err := r.Check(ctx, away); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrAway) {
			t.Errorf("a root not looked for: %v", err)
		}
	})
}

// A root that hangs when the roots are first looked for does not hold up the
// look past the limit and is asked once. That look out, its files are answered
// at once, and nobody else's wait for it. It is found when it answers.
func TestARootThatHangsAtTheStartIsFoundWhenItAnswers(t *testing.T) {
	media, film := folder(t)
	far, away := folder(t)
	_, outside := folder(t)
	r := named(t, media, far)
	const limit = time.Second
	m := standIn(t, r, limit)
	m.hang(far)
	soon(t, "the look", func() {
		if err := r.Look(); err != nil {
			t.Error(err)
		}
	})
	t0 := time.Now()
	for range 3 {
		if _, err := check(r, away); !errors.Is(err, ErrAway) {
			t.Errorf("hung: %v", err)
		}
	}
	if _, err := check(r, film); err != nil {
		t.Errorf("the other root: %v", err)
	}
	if _, err := check(r, outside); !errors.Is(err, ErrOutside) {
		t.Errorf("a path under no root: %v", err)
	}
	if d := time.Since(t0); d > limit/2 {
		t.Errorf("answered after %v", d)
	}
	if n := m.calls.Load(); n != 1 {
		t.Errorf("%d looks out, want one", n)
	}
	m.answer()
	soon(t, "found", func() {
		for {
			if got, err := check(r, away); err == nil && got == away {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}

// Nothing outside the roots is opened on the way to refusing it.
func TestNothingOutsideTheRootsIsOpened(t *testing.T) {
	media, _ := folder(t)
	other, _ := folder(t)
	_, outside := folder(t)
	out := link(t, outside, filepath.Join(media, "link.mkv"))
	var opened atomic.Int32
	for _, r := range []*Roots{named(t, media), looked(t, media, other)} {
		opens(r, &opened)
		for _, p := range []string{out, outside, os.Args[0]} {
			if _, err := check(r, p); !errors.Is(err, ErrOutside) {
				t.Errorf("%s: %v", p, err)
			}
		}
	}
	if n := opened.Load(); n != 0 {
		t.Errorf("%d opens", n)
	}
}

// A link from one root into another is read, also by a process that has not
// looked for the other yet.
func TestALinkIntoARootNotLookedForYet(t *testing.T) {
	a, _ := folder(t)
	b, film := folder(t)
	in := link(t, film, filepath.Join(a, "link.mkv"))
	soon(t, "the check", func() {
		if got, err := check(named(t, a, b), in); err != nil || got != film {
			t.Errorf("%q %v", got, err)
		}
	})
	// Also into a root configured by a link, by its resolved name.
	base, _ := folder(t)
	if got, err := check(named(t, a, link(t, b, filepath.Join(base, "b"))), film); err != nil || got != film {
		t.Errorf("by the resolved name: %q %v", got, err)
	}
}

// A file belongs to the longest root it lies under, by the root's configured
// name or its resolved one.
func TestTheLongestRootOwnsAFile(t *testing.T) {
	media, film := folder(t)
	inner := filepath.Join(media, "later")
	r := looked(t, media, inner)
	if _, err := check(r, filepath.Join(inner, "a.mkv")); !errors.Is(err, ErrAway) {
		t.Errorf("a file of the inner root, which is not there: %v, want away", err)
	}
	if _, err := check(r, film); err != nil {
		t.Errorf("the outer root: %v", err)
	}

	real, resolved := folder(t)
	base, _ := folder(t)
	r = looked(t, media, link(t, real, filepath.Join(base, "far")))
	if err := os.RemoveAll(real); err != nil {
		t.Fatal(err)
	}
	if _, err := check(r, resolved); !errors.Is(err, ErrAway) {
		t.Errorf("by the resolved name of a root that is gone: %v, want away", err)
	}
}

// A root is away when it does not answer, not when a file of it went.
func TestAway(t *testing.T) {
	media, _ := folder(t)
	far, film := folder(t)
	r := looked(t, media, far)
	m := standIn(t, r, 100*time.Millisecond)
	if r.Away(film) {
		t.Error("a root that answers")
	}
	if err := os.Rename(film, film+".old"); err != nil {
		t.Fatal(err)
	}
	if r.Away(film) {
		t.Error("a file renamed")
	}
	m.hang(far)
	if !r.Away(film) {
		t.Error("a root that hangs")
	}
}

// A root that is a file is a mistake of the configuration.
func TestARootThatIsNoFolderIsAnError(t *testing.T) {
	media, file := folder(t)
	if err := named(t, media, file).Look(); err == nil || !strings.Contains(err.Error(), "is no folder") {
		t.Errorf("%v", err)
	}
}
