package paths

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zaentrum/live-worker/internal/names"
)

// With several roots, asking what a name's check failed for follows the root
// its path lies under: one that hangs holds up nothing on another, however
// often it is asked. All of them are asked only for a path that leads out.
func TestAskingAboutANameLeavesTheOtherRootsAlone(t *testing.T) {
	media, fast := t.TempDir(), t.TempDir()
	table, err := names.NewTable(map[string]string{"media": media, "fast": fast})
	if err != nil {
		t.Fatal(err)
	}
	r, err := New([]string{fast, media})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(media, "a.mkv"), filepath.Join(fast, "a.mkv")} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r.SetLimit(100 * time.Millisecond)
	held := make(chan struct{})
	defer close(held)
	var mu sync.Mutex
	var asked [][]string
	check := r.check
	r.check = func(table names.Table, name string, roots []string) (string, error) {
		mu.Lock()
		asked = append(asked, slices.Clone(roots))
		mu.Unlock()
		// The rule follows every root it is given (nil: every place), and fast hangs.
		if roots == nil || slices.Contains(roots, fast) {
			<-held
		}
		return check(table, name, roots)
	}
	gone := filepath.Join(media, "gone.mkv")
	for range 20 {
		if err := r.Named(context.Background(), table, "media:/gone.mkv", gone, fs.ErrNotExist); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("a missing file beside a root that hangs: %v", err)
		}
	}
	if _, err := r.Check(context.Background(), filepath.Join(media, "a.mkv")); err != nil {
		t.Errorf("a file that is there, after that: %v", err)
	}
	// A link that leads out of its root: all of them are asked, and the one that
	// hangs is then the answer, which counts against neither root's calls.
	out := filepath.Join(media, "out.mkv")
	if err := os.Symlink(filepath.Join(t.TempDir(), "b.mkv"), out); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	asked = nil
	mu.Unlock()
	if err := r.Named(context.Background(), table, "media:/out.mkv", out, ErrOutside); !errors.Is(err, ErrAway) {
		t.Errorf("a path that leads out, with a root that hangs: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := [][]string{{media}, {fast, media}}; !slices.EqualFunc(asked, want, slices.Equal) {
		t.Errorf("asked about %v, want %v", asked, want)
	}
}

// Asking what a name's check failed for is a call on the storage like any
// other: one that does not answer is ErrAway within the limit, and says
// nothing about the file.
func TestAskingAboutANameHasTheLimit(t *testing.T) {
	media := t.TempDir()
	fast := filepath.Join(t.TempDir(), "fast")
	table, err := names.NewTable(map[string]string{"media": media, "fast": fast})
	if err != nil {
		t.Fatal(err)
	}
	r, err := New([]string{media})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(fast, "a.mkv")
	held := make(chan struct{})
	defer close(held)
	r.SetLimit(100 * time.Millisecond)
	r.SetBefore(func(path string) {
		if strings.HasPrefix(path, fast) {
			<-held
		}
	})
	start := time.Now()
	if err := r.Named(context.Background(), table, "fast:/a.mkv", p, fs.ErrNotExist); !errors.Is(err, ErrAway) {
		t.Errorf("%v, want %v", err, ErrAway)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("waited %s", took)
	}
}
