package supervisor

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/client"
	"github.com/zaentrum/live-worker/internal/names"
)

// Sources given by their names, "<volume>:/path": the worker makes each a path
// by its own mount table. The volumes here are mounted at folders of the test,
// not where the catalog has them.

// logBuffer is the log's text while the test runs.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func logged(t *testing.T) *logBuffer {
	t.Helper()
	l := &logBuffer{}
	log.SetOutput(l)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return l
}

func table(t *testing.T, places map[string]string) names.Table {
	t.Helper()
	tab, err := names.NewTable(places)
	if err != nil {
		t.Fatal(err)
	}
	return tab
}

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// twoVolumes is a supervisor whose table has media at the harness's media
// root and fast at another, both roots.
func twoVolumes(t *testing.T, tweak ...func(*Config)) (h *harness, fast string) {
	t.Helper()
	fast = t.TempDir()
	h = start(t, 1, 1, func(c *Config) {
		c.MediaRoots = append(c.MediaRoots, fast)
		c.Volumes = table(t, map[string]string{"media": c.MediaRoots[0], "fast": fast})
		for _, f := range tweak {
			f(c)
		}
	})
	return h, fast
}

// Two volumes hold the same path: each name is its own file, opened at the
// place of its volume, by every kind of job, and nothing kept by file is shared
// between the two.
func TestTwoVolumesWithTheSamePathAreTwoSources(t *testing.T) {
	h, fast := twoVolumes(t)
	for dir, text := range map[string]string{h.media: "from-media", fast: "from-fast"} {
		put(t, filepath.Join(dir, "films", "echo.mkv"), text)
		put(t, filepath.Join(dir, "films", "echo.m3u8"), text)
		put(t, filepath.Join(dir, "films", "broken.mkv"), text)
	}
	ctx := context.Background()
	for volume, text := range map[string]string{"media": "from-media", "fast": "from-fast"} {
		file := volume + ":/films/echo.mkv"
		o, err := h.c.Segment(ctx, seg(file, 0))
		if err != nil || !strings.HasSuffix(string(o.Init), text) {
			t.Errorf("%s: segment %v %v", file, o, err)
		}
		if o, err := h.c.Init(ctx, seg(file, 0)); err != nil || !strings.HasSuffix(string(o.Init), text) {
			t.Errorf("%s: init %v %v", file, o, err)
		}
		if doc, err := h.c.Subtitle(ctx, api.SubtitleRequest{Source: api.Source{Path: file}}); err != nil || string(doc) != "WEBVTT\n\n"+text {
			t.Errorf("%s: subtitles %q %v", file, doc, err)
		}
		rendition := seg("", 0)
		rendition.Source = api.Source{Rendition: volume + ":/films/echo.m3u8"}
		if o, err := h.c.Segment(ctx, rendition); err != nil || !strings.HasSuffix(string(o.Init), text) {
			t.Errorf("%s: rendition %v %v", volume, o, err)
		}
	}
	// The status says of a file what the asker said: its name, never the path
	// here, which what is kept by file goes by.
	for _, l := range h.s.State().Lanes {
		for _, w := range l.Workers {
			if w.LastSource != "" && !strings.HasPrefix(w.LastSource, "media:/") && !strings.HasPrefix(w.LastSource, "fast:/") {
				t.Errorf("%s last read %q", w.ID, w.LastSource)
			}
		}
	}
	// The circuit of one volume's file is not the other's.
	for i := range 3 {
		_, _ = h.c.Segment(ctx, seg("media:/films/broken.mkv", i))
	}
	if _, err := h.c.Segment(ctx, seg("media:/films/broken.mkv", 5)); client.ClassOf(err) != api.ClassCircuit {
		t.Errorf("media: %v", err)
	}
	if _, err := h.c.Segment(ctx, seg("fast:/films/broken.mkv", 5)); client.ClassOf(err) != api.ClassSource {
		t.Errorf("fast: %v", err)
	}
	// A full path still is a source, and the same one as its name.
	if o, err := h.c.Segment(ctx, seg(filepath.Join(fast, "films", "echo.mkv"), 0)); err != nil || !strings.HasSuffix(string(o.Init), "from-fast") {
		t.Errorf("a full path: %v %v", o, err)
	}
}

// /v1/status says of a source what its request said, a name or a full path, for
// the workers and for the open circuits; and a slot that last read a file is
// found for it in either form.
func TestTheStatusSaysASourceAsItWasAsked(t *testing.T) {
	h := start(t, 2, 0, func(c *Config) {
		c.Volumes = table(t, map[string]string{"media": c.MediaRoots[0]})
	})
	put(t, filepath.Join(h.media, "a.mkv"), "x")
	put(t, filepath.Join(h.media, "broken.mkv"), "x")
	full := filepath.Join(h.media, "a.mkv")
	read := func() (ids, sources []string) {
		for _, l := range h.s.State().Lanes {
			for _, w := range l.Workers {
				if w.LastSource != "" {
					ids, sources = append(ids, w.ID), append(sources, w.LastSource)
				}
			}
		}
		return ids, sources
	}
	// The second worker read the file last: it, not the first that is free, is
	// the one for it, however the file is asked for.
	h.s.mu.Lock()
	h.s.all[1].lastSource = full
	second := h.s.all[1].id
	h.s.mu.Unlock()
	first := []string{second}
	for i, asked := range []string{"media:/a.mkv", full, "media:/a.mkv"} {
		if _, err := h.c.Segment(context.Background(), seg(asked, i)); err != nil {
			t.Fatal(err)
		}
		ids, sources := read()
		if len(ids) != 1 || !slices.Equal(ids, first) || sources[0] != asked {
			t.Errorf("asked %q: the status says %q of %q, want the one worker %q", asked, sources, ids, first)
		}
	}
	for i := range 3 {
		_, _ = h.c.Segment(context.Background(), seg("media:/broken.mkv", i))
	}
	if open := h.s.State().Circuits; len(open) != 1 || open[0].Source != "media:/broken.mkv" {
		t.Errorf("open circuits %+v", open)
	}
}

// What a name can be refused as. Only "not there" says something about the
// file (422); a volume the table lacks or whose folder is gone is storage-away
// (503) and the log names it.
func TestWhatANameIsRefusedAs(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "not-mounted")
	outside := t.TempDir()
	h := start(t, 1, 0, func(c *Config) {
		c.Volumes = table(t, map[string]string{"media": c.MediaRoots[0], "fast": gone, "other": outside})
	})
	put(t, filepath.Join(outside, "secret.mkv"), "x")
	if err := os.Symlink(filepath.Join(outside, "secret.mkv"), filepath.Join(h.media, "out.mkv")); err != nil {
		t.Fatal(err)
	}
	l := logged(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		status int
		class  string
		log    string
	}{
		"archive:/a.mkv":    {503, api.ClassStorage, "supervisor: volume archive: not-mounted"},
		"fast:/a.mkv":       {503, api.ClassStorage, "supervisor: volume fast: storage-away"},
		"media:/gone.mkv":   {422, api.ClassSource, ""},
		"media:/out.mkv":    {400, api.ClassBad, ""},
		"other:/secret.mkv": {400, api.ClassBad, ""}, // under no media root
		"media:/../a.mkv":   {400, api.ClassBad, ""},
		"Media:/a.mkv":      {400, api.ClassBad, ""},
		"media:a.mkv":       {400, api.ClassBad, ""},
	} {
		for what, run := range map[string]func() error{
			"segment":   func() error { return segment(h, name) },
			"subtitles": func() error { return subtitles(h, name) },
		} {
			err := run()
			var e *client.Error
			if !asError(err, &e) || e.Status != tc.status || e.Class() != tc.class {
				t.Errorf("%s %s: %v, want %d %s", what, name, err, tc.status, tc.class)
			}
		}
		if tc.log != "" && !strings.Contains(l.String(), tc.log) {
			t.Errorf("%s: the log says nothing of %q:\n%s", name, tc.log, l)
		}
	}
	if _, err := h.c.Init(ctx, seg("fast:/a.mkv", 0)); client.ClassOf(err) != api.ClassStorage {
		t.Errorf("init: %v", err)
	}
	// An answer for a volume that is away holds no name and no path.
	res, err := http.Post(h.url+"/v1/subtitle", "application/json", strings.NewReader(`{"source":{"path":"fast:/a.mkv"}}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if want := `{"error":"storage-away","class":"storage-away"}` + "\n"; string(b) != want {
		t.Errorf("answer %q, want %q", b, want)
	}
}

// Without MEDIA_VOLUMES media is at /var/lib/katalog and every other volume
// below /var/lib/katalog-volumes, where a test has mounted nothing: a further
// volume that is not there is not mounted, media's is away.
func TestTheDefaultTableSaysWhatIsNotMounted(t *testing.T) {
	for _, dir := range []string{"/var/lib/katalog", "/var/lib/katalog-volumes"} {
		if _, err := os.Stat(dir); err == nil {
			t.Skip(dir + " exists here")
		}
	}
	h := start(t, 1, 0, nil)
	l := logged(t)
	for name, want := range map[string]string{
		"fast:/a.mkv":  "supervisor: volume fast: not-mounted",
		"media:/a.mkv": "supervisor: volume media: storage-away",
	} {
		if err := segment(h, name); client.ClassOf(err) != api.ClassStorage {
			t.Errorf("%s: %v, want storage-away", name, err)
		}
		if !strings.Contains(l.String(), want) {
			t.Errorf("%s: the log says nothing of %q:\n%s", name, want, l)
		}
	}
}

// A volume whose storage hangs is storage-away for its names, and the other
// volume plays on.
func TestAVolumeThatDoesNotAnswerIsStorageAway(t *testing.T) {
	h, fast := twoVolumes(t)
	h.s.roots.SetLimit(200 * time.Millisecond)
	put(t, filepath.Join(h.media, "a.mkv"), "x")
	put(t, filepath.Join(fast, "a.mkv"), "x")
	if err := segment(h, "fast:/a.mkv"); err != nil {
		t.Fatal(err)
	}
	l := logged(t)
	answer := hang(t, h.s, fast)
	defer answer()
	isAway(t, "fast:/a.mkv", segment(h, "fast:/a.mkv"))
	if !strings.Contains(l.String(), "supervisor: volume fast: storage-away") {
		t.Errorf("the log:\n%s", l)
	}
	if err := segment(h, "media:/a.mkv"); err != nil {
		t.Errorf("media: %v", err)
	}
}

// The status says that names are read, which a caller sends only then.
func TestTheStatusSaysFileNames(t *testing.T) {
	h := start(t, 1, 0, nil)
	res, err := http.Get(h.url + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if !bytes.Contains(b, []byte(`,"fileNames":1}`)) {
		t.Errorf("status: %s", b)
	}
}
