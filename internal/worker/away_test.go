package worker

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asticode/go-astiav"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/client"
	"github.com/zaentrum/live-worker/internal/paths"
	"github.com/zaentrum/live-worker/internal/testpkg"
)

// A worker process answers a source whose media root does not answer with 503
// storage-away, a segment's and a subtitle's alike, and another root's sources
// meanwhile as ever.
func TestASourceOfAHungRootIsStorageAway(t *testing.T) {
	f := newFixture(t)
	film := filepath.Join(f.tmp, "film.mkv")
	if err := os.WriteFile(film, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(f.tmp)
	if err != nil {
		t.Fatal(err)
	}
	f.w.roots.SetLimit(200 * time.Millisecond)
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	f.w.roots.SetBefore(func(path string) {
		if strings.HasPrefix(path, f.tmp) || strings.HasPrefix(path, real) {
			<-held
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	away := func(what string, err error) {
		t.Helper()
		var e *client.Error
		if !errors.As(err, &e) || e.Class() != api.ClassStorage || e.Status != http.StatusServiceUnavailable || e.Body.Error != "storage-away" {
			t.Errorf("%s: %v", what, err)
		}
	}
	_, err = f.c.Segment(ctx, videoReq(api.Source{Path: film}, 0, 144, 300, grid(0, 6, 0)))
	away("a segment", err)
	_, err = f.c.Subtitle(ctx, api.SubtitleRequest{Source: api.Source{Path: film}})
	away("a subtitle", err)
	_, err = f.c.Segment(ctx, videoReq(api.Source{Path: filepath.Join(f.td, "missing.mkv")}, 0, 144, 300, grid(0, 6, 0)))
	if client.ClassOf(err) != api.ClassSource {
		t.Errorf("the other root: %v", err)
	}
}

// A root that stops answering between the check before a subtitle job and the
// job's own is storage-away too: the file is not read the long way round.
func TestASubtitleWhoseRootHangsUnderItIsStorageAway(t *testing.T) {
	f := newFixture(t)
	film := filepath.Join(f.tmp, "subs.mkv")
	b, err := os.ReadFile(filepath.Join(f.td, "subs.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(film, b, 0o644); err != nil {
		t.Fatal(err)
	}
	f.w.roots.SetLimit(200 * time.Millisecond)
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	var opening atomic.Bool
	f.w.beforeOpen = func(*astiav.FormatContext) { opening.Store(true) }
	f.w.roots.SetBefore(func(string) {
		if opening.Load() {
			<-held
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = f.c.Subtitle(ctx, api.SubtitleRequest{Source: api.Source{Path: film}})
	if client.ClassOf(err) != api.ClassStorage {
		t.Errorf("%v", err)
	}
}

// With one root a job's process asks the storage for what it did before there
// could be several: a name resolved and a stat each time the source is checked.
func TestOneRootCostsAWorkerNoCallMore(t *testing.T) {
	td, err := testpkg.Testdata()
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, td)
	var calls atomic.Int32
	f.w.roots.SetBefore(func(string) { calls.Add(1) })
	ctx := context.Background()
	src := api.Source{Path: filepath.Join(f.td, "sdr.mkv")}
	req := func(i int) api.Request { return videoReq(src, 0, 144, 300, grid(float64(i), float64(i+1), i)) }
	count := func(what string, want int32, run func() error) {
		t.Helper()
		calls.Store(0)
		if err := run(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if n := calls.Load(); n != want {
			t.Errorf("%s: %d calls on the storage, want %d", what, n, want)
		}
	}
	segment := func(i int) func() error {
		return func() error { _, err := f.c.Segment(ctx, req(i)); return err }
	}
	init := func() error {
		_, err := f.c.Init(ctx, videoReq(src, 0, 144, 300, nil))
		return err
	}
	count("a first segment", 2, segment(0))
	count("a warm segment", 2, segment(1))
	count("an init", 2, init)
	count("an init kept", 2, init)
	// A subtitle job checks twice: before it, and for what it opens itself.
	count("a subtitle", 4, func() error {
		_, err := f.c.Subtitle(ctx, api.SubtitleRequest{Source: api.Source{Path: filepath.Join(f.td, "subs.mkv")}})
		return err
	})
}

// A check that could not be made says nothing about the source.
func TestABusyRootIsBusy(t *testing.T) {
	class, _, status := classify(&os.PathError{Op: "read", Path: "/m/a.mkv", Err: paths.ErrBusy})
	if class != api.ClassBusy || status != http.StatusServiceUnavailable {
		t.Errorf("%s %d", class, status)
	}
}
