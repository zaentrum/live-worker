package worker

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/client"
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
