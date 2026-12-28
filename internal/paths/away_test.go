package paths

import (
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
	file = filepath.Join(dir, "a.mkv")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, file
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

// A root that is not there is started without: its files are away, another
// root's are read, and it is found once it is there.
func TestARootThatIsNotThereIsFoundWhenItComes(t *testing.T) {
	media, film := folder(t)
	base, _ := folder(t)
	missing := filepath.Join(base, "later")
	r := named(t, media, missing)
	if err := r.Look(); err != nil {
		t.Fatal(err)
	}
	if got := r.Missing(); len(got) != 1 || got[0] != missing {
		t.Fatalf("missing %q", got)
	}
	if got, err := r.Check(film); err != nil || got != film {
		t.Errorf("the other root: %q %v", got, err)
	}
	later := filepath.Join(missing, "b.mkv")
	if _, err := r.Check(later); !errors.Is(err, ErrAway) || errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file of the missing root: %v, want away", err)
	}
	if err := os.Mkdir(missing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(later, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Look(); err != nil || len(r.Missing()) != 0 {
		t.Fatalf("looked again: %v, missing %q", err, r.Missing())
	}
	if got, err := r.Check(later); err != nil || got != later {
		t.Errorf("after it came: %q %v", got, err)
	}
	// And it goes away again: its files are not called missing.
	if err := os.RemoveAll(missing); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Check(later); !errors.Is(err, ErrAway) {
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
		if _, err := r.Check(filepath.Join(root, "a.mkv")); !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrAway) {
			t.Errorf("%s: %v, want missing", root, err)
		}
	}
}

// A root that stops answering is given up after the limit, holds no more than
// mostHeld calls, keeps nothing from another root and comes back.
func TestAHungRootIsGivenUpAndComesBack(t *testing.T) {
	media, film := folder(t)
	far, away := folder(t)
	r := named(t, media, far)
	if err := r.Look(); err != nil {
		t.Fatal(err)
	}
	m := standIn(t, r, 100*time.Millisecond)
	m.hang(far)
	var wg sync.WaitGroup
	for range 3 * mostHeld {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.Check(away); !errors.Is(err, ErrAway) {
				t.Errorf("hung: %v", err)
			}
		}()
	}
	soon(t, "the other root", func() {
		if got, err := r.Check(film); err != nil || got != film {
			t.Errorf("the other root: %q %v", got, err)
		}
	})
	soon(t, "the calls", wg.Wait)
	if n := m.calls.Load(); n != mostHeld {
		t.Errorf("%d calls on the hung root, want %d", n, mostHeld)
	}
	// With all of them out, the next is refused at once, asking nothing.
	r.SetLimit(time.Minute)
	soon(t, "one more", func() {
		if _, err := r.Check(away); !errors.Is(err, ErrAway) {
			t.Errorf("one more: %v", err)
		}
	})
	if n := m.calls.Load(); n != mostHeld {
		t.Errorf("%d calls after one more", n)
	}
	r.SetLimit(100 * time.Millisecond)
	m.answer()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		got, err := r.Check(away)
		if err == nil && got == away {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("did not come back: %q %v", got, err)
		}
	}
}

// A root that hangs when the roots are first looked for does not hold up the
// look past the limit, is asked once, and is found when it answers.
func TestARootThatHangsAtTheStartIsFoundWhenItAnswers(t *testing.T) {
	media, film := folder(t)
	far, away := folder(t)
	r := named(t, media, far)
	m := standIn(t, r, 100*time.Millisecond)
	m.hang(far)
	soon(t, "the look", func() {
		if err := r.Look(); err != nil {
			t.Error(err)
		}
	})
	soon(t, "files", func() {
		if _, err := r.Check(film); err != nil {
			t.Errorf("the other root: %v", err)
		}
		for range 3 {
			if _, err := r.Check(away); !errors.Is(err, ErrAway) {
				t.Errorf("hung: %v", err)
			}
		}
	})
	if n := m.calls.Load(); n != 1 {
		t.Errorf("%d looks out, want one", n)
	}
	m.answer()
	soon(t, "found", func() {
		if got, err := r.Check(away); err != nil || got != away {
			t.Errorf("after it answered: %q %v", got, err)
		}
	})
}

// With one root that answers, a check is one call of the storage, and a job
// that ends at once is not watched with any.
func TestOneRootIsAskedOnceForACheck(t *testing.T) {
	media, film := folder(t)
	r := named(t, media)
	if err := r.Look(); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	r.SetBefore(func(string) { calls.Add(1) })
	for range 3 {
		if got, err := r.Check(film); err != nil || got != film {
			t.Fatalf("%q %v", got, err)
		}
	}
	done, returned := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(returned)
		r.Guard(done, film, func() { t.Error("given up") })
	}()
	time.Sleep(50 * time.Millisecond)
	close(done)
	<-returned
	if n := calls.Load(); n != 3 {
		t.Errorf("%d calls of the storage for 3 checks", n)
	}
}

// A stat can be answered from what the client keeps while the server is away:
// Check opens the file too, and gives up on an open that hangs.
func TestCheckOpensTheFile(t *testing.T) {
	media, film := folder(t)
	r := named(t, media)
	r.SetLimit(100 * time.Millisecond)
	held, returned := make(chan struct{}), make(chan struct{})
	var opened atomic.Bool
	was := openFile
	openFile = func(p string) (*os.File, error) {
		opened.Store(true)
		defer close(returned)
		<-held
		return was(p)
	}
	t.Cleanup(func() {
		close(held)
		if opened.Load() {
			<-returned
		}
		openFile = was
	})
	soon(t, "the check", func() {
		if _, err := r.Check(film); !errors.Is(err, ErrAway) {
			t.Errorf("an open that hangs: %v", err)
		}
	})
}

// A root that is a file is a mistake of the configuration.
func TestARootThatIsNoFolderIsAnError(t *testing.T) {
	_, file := folder(t)
	if err := named(t, file).Look(); err == nil || !strings.Contains(err.Error(), "is no folder") {
		t.Errorf("%v", err)
	}
}

// Guard gives up on a root that stops answering while a file of it is read,
// and on no other: a read that only takes long goes on.
func TestGuardGivesUpOnlyWhenTheRootDoesNotAnswer(t *testing.T) {
	media, film := folder(t)
	r := named(t, media)
	m := standIn(t, r, 100*time.Millisecond)
	done := make(chan struct{})
	gone := make(chan struct{}, 1)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		r.Guard(done, film, func() { gone <- struct{}{} })
	}()
	select {
	case <-gone:
		t.Fatal("given up on a root that answers")
	case <-time.After(400 * time.Millisecond):
	}
	m.hang(media)
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("not given up")
	}
	soon(t, "the guard", func() { <-returned })
	close(done)
}
