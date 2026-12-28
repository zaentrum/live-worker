package supervisor

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// What a caller that sends full paths is answered, and what is logged about
// it, byte for byte: testdata/golden-full-paths.txt was written by this test
// run against the code from before files were also taken by their names. Only
// the status's "fileNames" is new, and is taken out before comparing.
//
//	go test ./internal/supervisor -run TestFullPathsAnswerAsBefore -golden-update

var goldenUpdate = flag.Bool("golden-update", false, "write testdata/golden-full-paths.txt anew")

func TestFullPathsAnswerAsBefore(t *testing.T) {
	h := start(t, 1, 0, nil)
	other := t.TempDir()
	film := h.file(t, "a.mkv")
	playlist := h.file(t, "index.m3u8")
	bad := h.file(t, "bad.mkv")
	away := filepath.Join(other, "elsewhere.mkv")
	if err := os.WriteFile(away, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(h.media, "out.mkv")
	if err := os.Symlink(away, out); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(h.media, "folder.mkv")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	var logged bytes.Buffer
	flags := log.Flags()
	log.SetOutput(&logged)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(flags)
	})

	var got strings.Builder
	record := func(name, method, path, body string) {
		t.Helper()
		logged.Reset()
		req, err := http.NewRequest(method, h.url+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&got, "== %s\n%d\n", name, res.StatusCode)
		for _, k := range []string{"Content-Type", "Retry-After", "Live-Worker-Result", "Live-Worker-Init-Length",
			"Live-Worker-Codec", "Live-Worker-Slot", "Live-Worker-Attempts"} {
			if v := res.Header.Get(k); v != "" {
				fmt.Fprintf(&got, "%s: %s\n", k, v)
			}
		}
		fmt.Fprintf(&got, "%s\n", strings.TrimRight(string(b), "\n"))
		if logged.Len() > 0 {
			fmt.Fprintf(&got, "log: %s\n", strings.TrimRight(logged.String(), "\n"))
		}
	}
	video := `"video":{"height":720,"bitrateKbps":3000},"segment":{"index":0,"start":0,"end":6}`
	job := func(name, path string) {
		t.Helper()
		record(name, "POST", "/v1/segment", `{"source":{"path":"`+path+`"},`+video+`}`)
	}
	job("a segment", film)
	record("an init", "POST", "/v1/init", `{"source":{"path":"`+film+`"},"video":{"height":720,"bitrateKbps":3000}}`)
	record("a rendition", "POST", "/v1/segment", `{"source":{"rendition":"`+playlist+`"},`+video+`}`)
	record("subtitles", "POST", "/v1/subtitle", `{"source":{"path":"`+film+`"},"stream":0}`)
	job("a relative path", "movies/a.mkv")
	job("an unclean path", h.media+"/./a.mkv")
	job("a path with a bar", h.media+"/a|b.mkv")
	job("a path outside the roots", away)
	job("a link that leads out", out)
	job("a folder", dir)
	job("a missing file", filepath.Join(h.media, "gone.mkv"))
	record("subtitles of a missing file", "POST", "/v1/subtitle", `{"source":{"path":"`+filepath.Join(h.media, "gone.mkv")+`"}}`)
	record("subtitles of a path outside", "POST", "/v1/subtitle", `{"source":{"path":"`+away+`"}}`)
	record("a rendition that is no playlist", "POST", "/v1/segment", `{"source":{"rendition":"`+film+`"},`+video+`}`)
	record("an unknown field", "POST", "/v1/segment", `{"source":{"path":"`+film+`","name":"x"},`+video+`}`)
	record("no source", "POST", "/v1/segment", `{"source":{},`+video+`}`)
	job("a segment that fails", bad)
	job("a segment that failed a moment ago", bad)
	record("status", "GET", "/v1/status", "")
	record("ready", "GET", "/readyz", "")
	record("alive", "GET", "/healthz", "")

	text := got.String()
	resolved := func(p string) string {
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, p := range []struct{ path, as string }{
		{resolved(h.media), "{media}"}, {resolved(other), "{other}"}, {h.media, "{media}"}, {other, "{other}"},
	} {
		text = strings.ReplaceAll(text, p.path, p.as)
	}
	// What is measured differs from run to run.
	text = regexp.MustCompile(`,"(pid|rss|upSec|busySec)":[0-9.e+-]+`).ReplaceAllString(text, "")
	text = regexp.MustCompile(`"retryAfterMs":[0-9]+`).ReplaceAllString(text, `"retryAfterMs":0`)
	text = strings.Replace(text, `,"fileNames":1`, "", 1)

	golden := filepath.Join("testdata", "golden-full-paths.txt")
	if *goldenUpdate {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if text != string(want) {
		t.Errorf("answers with full paths differ from before:\n--- got\n%s\n--- want\n%s", text, want)
	}
}
