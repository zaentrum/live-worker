package worker

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asticode/go-astiav"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/internal/testmkv"
)

// read is one subtitle job, by the file's index or with it off, with nothing
// kept from an earlier read.
func (f *fixture) read(t *testing.T, path string, stream int, start float64, byIndex bool) (string, string, error) {
	t.Helper()
	f.w.noIndex, f.w.texts = !byIndex, keptTexts{}
	defer func() { f.w.noIndex = false }()
	return f.readKeeping(t, path, stream, start)
}

// readKeeping is read with what the worker kept.
func (f *fixture) readKeeping(t *testing.T, path string, stream int, start float64) (string, string, error) {
	t.Helper()
	req := api.SubtitleRequest{Source: api.Source{Path: path}, Stream: stream, StartSec: start}
	j := f.w.newJob(api.KindSubtitle, 0, 0, time.Minute)
	doc, _, how, err := f.w.runSubtitle(context.Background(), j, req)
	return string(doc), how, err
}

// same fails unless the file read by its index, and as the worker reads it
// with the index at hand, gives the document a read of the whole file gives;
// how names the way the worker has to take.
func (f *fixture) same(t *testing.T, path string, stream int, start float64, how string) string {
	t.Helper()
	want, _, wantErr := f.read(t, path, stream, start, false)
	got, took, err := f.read(t, path, stream, start, true)
	switch {
	case (err == nil) != (wantErr == nil):
		t.Errorf("%s stream %d from %g: %v, a full read: %v", filepath.Base(path), stream, start, err, wantErr)
	case got != want:
		t.Errorf("%s stream %d from %g (%s):\n%s\nwant\n%s", filepath.Base(path), stream, start, took, got, want)
	case err == nil && took != how:
		t.Errorf("%s stream %d from %g: read by %q, want %q", filepath.Base(path), stream, start, took, how)
	}
	return want
}

// starts are where the documents are asked from: the start, every few seconds
// to past the end, and the edges of the 30 seconds read before the start.
func starts(end float64) []float64 {
	out := []float64{0, 0.001, 29.999, 30, 30.001, 31, 31.007, 33, 61.007, 120.063, 126.25, 140, 170.07, end + 30, end + 100}
	for s := 1.5; s < end+40; s += 3.7 {
		out = append(out, s)
	}
	return out
}

// cue is the text of an event of a test file in its codec's block form.
func cue(codec string, i int, text string) string {
	if codec == "S_TEXT/ASS" {
		return fmt.Sprintf("%d,0,Default,,0,0,0,,%s", i, text)
	}
	return text
}

// spec is a file of 200 s with a plain, an ASS, a compressed and a
// header-stripped track: cues of every length, some without one, some at one
// time, stretches without any.
func spec() testmkv.Spec {
	s := testmkv.Spec{Seconds: 200, Tracks: []testmkv.Track{
		{Codec: "S_TEXT/UTF8"}, {Codec: "S_TEXT/ASS"}, {Codec: "S_TEXT/UTF8", Zlib: true},
		{Codec: "S_TEXT/UTF8", Strip: []byte("- ")},
	}}
	ats := []int64{0, 900, 1000, 1000, 4999, 5000, 5001, 12000, 33000, 33100, 33200, 61007, 90000, 90063, 140000, 141000}
	for n, track := range s.Tracks {
		for i, at := range ats {
			at += int64(n) * 7
			duration := int64(900 + 400*(i%5))
			switch i {
			case 3:
				duration = 80000 // still shows long after later ones have gone
			case 6, 13:
				duration = 0 // a block without a duration
			}
			text := fmt.Sprintf("track %d cue %d", n, i)
			if track.Strip != nil {
				text = "- " + text
			}
			s.Events = append(s.Events, testmkv.Event{Track: n, At: at, Duration: duration, Text: cue(track.Codec, i, text)})
		}
	}
	return s
}

func (f *fixture) write(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(f.tmp, name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// ownBytes makes the libraries read data in place of the files they open: a
// disk that is slow, hangs or fails. read is asked before every read, with the
// offset it starts at, and its error ends it.
func (f *fixture) ownBytes(t *testing.T, data []byte, read func(offset int64) error) {
	t.Helper()
	f.w.beforeOpen = func(fc *astiav.FormatContext) {
		offset := int64(0)
		pb, err := astiav.AllocIOContext(16<<10, false, func(b []byte) (int, error) {
			if err := read(offset); err != nil {
				return 0, err
			}
			if offset >= int64(len(data)) {
				return 0, io.EOF
			}
			n := copy(b, data[offset:])
			offset += int64(n)
			return n, nil
		}, func(to int64, whence int) (int64, error) {
			switch whence {
			case io.SeekStart:
				offset = to
			case io.SeekCurrent:
				offset += to
			case io.SeekEnd:
				offset = int64(len(data)) + to
			default: // AVSEEK_SIZE
				return int64(len(data)), nil
			}
			return offset, nil
		}, nil)
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(pb.Free)
		fc.SetPb(pb)
	}
}

// gap is a file of 60 s with a line near its start and one near its end.
func gap() ([]byte, testmkv.Layout) {
	return testmkv.Write(testmkv.Spec{Seconds: 60, Rate: 48000, NoStats: true,
		Tracks: []testmkv.Track{{Codec: "S_TEXT/UTF8"}},
		Events: []testmkv.Event{{At: 1000, Duration: 500, Text: "first"}, {At: 59000, Duration: 500, Text: "last"}}})
}

// A read through a file takes as long as its disk lets it, over a long stretch
// without a line of the track too: what it reads is its progress.
func TestSubtitlesReadOverALongStretchWithoutALine(t *testing.T) {
	f := newFixture(t)
	data, at := gap()
	p := f.write(t, "gap.mkv", data)
	f.w.cfg.Stall = 600 * time.Millisecond
	f.ownBytes(t, data, func(offset int64) error {
		if offset > 1<<20 && offset < at.Cues {
			time.Sleep(8 * time.Millisecond)
		}
		return nil
	})
	for start, want := range map[float64]string{0: "first", 40: "last"} {
		f.w.texts = keptTexts{}
		began := time.Now()
		doc, err := f.c.Subtitle(context.Background(), api.SubtitleRequest{Source: api.Source{Path: p}, StartSec: start})
		if err != nil || !strings.Contains(string(doc), want) || !strings.Contains(string(doc), "last") {
			t.Errorf("from %g s: %v\n%s", start, err, doc)
		}
		if took := time.Since(began); took < 2*f.w.cfg.Stall {
			t.Errorf("from %g s: the read took %s, too short to have stalled", start, took)
		}
	}
}

// A read that gives nothing at all for the stall time is ended.
func TestASubtitleReadThatHangsIsEnded(t *testing.T) {
	f := newFixture(t)
	data, at := gap()
	p := f.write(t, "gap.mkv", data)
	f.w.cfg.Stall = 600 * time.Millisecond
	hung := false
	f.ownBytes(t, data, func(offset int64) error {
		if !hung && offset > 1<<20 && offset < at.Cues {
			hung = true
			time.Sleep(2 * time.Second)
		}
		return nil
	})
	doc, err := f.c.Subtitle(context.Background(), api.SubtitleRequest{Source: api.Source{Path: p}})
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Errorf("%v\n%s", err, doc)
	}
}

// A read that fails is an error, wherever in the read it happens: never the
// lines read so far, or none, as if they were the track.
func TestSubtitlesOfAReadThatFails(t *testing.T) {
	f := newFixture(t)
	s := spec()
	data, at := testmkv.Write(s)
	p := f.write(t, "failing.mkv", data)
	for name, c := range map[string]struct {
		byIndex  bool
		start    float64
		from, to int64 // the bytes that cannot be read
	}{
		"read through":                   {false, 0, int64(len(data)) / 2, at.Cues},
		"from a position, read through":  {false, 70, int64(len(data)) / 2, at.Cues},
		"from a position, by the index":  {true, 100, int64(len(data)) / 4, at.Cues},
		"from a position in the damage":  {false, 170, int64(len(data)) / 2, at.Cues},
		"only the end of the file fails": {false, 0, at.Cues, int64(len(data))},
	} {
		f.ownBytes(t, data, func(offset int64) error {
			if offset >= c.from && offset < c.to {
				return astiav.ErrEio
			}
			return nil
		})
		doc, how, err := f.read(t, p, 0, c.start, c.byIndex)
		if err == nil {
			t.Errorf("%s: no error, read by %q\n%s", name, how, doc)
		}
		if _, ok := f.w.texts.get(fileIdentity(p), 0); ok {
			t.Errorf("%s: its lines are kept", name)
		}
	}
	// One read fails and the next ones do not: the demuxer goes on past what
	// it lost and comes to the end of the file.
	failed := false
	f.ownBytes(t, data, func(offset int64) error {
		if !failed && offset >= int64(len(data))/2 && offset < at.Cues {
			failed = true
			return astiav.ErrEio
		}
		return nil
	})
	if doc, how, err := f.read(t, p, 0, 0, false); err == nil || !failed {
		t.Errorf("one failed read: %v, read by %q\n%s", err, how, doc)
	}
}

// A file that ends early is not a failing read: the lines it has are served.
func TestSubtitlesOfAFileThatEndsEarly(t *testing.T) {
	f := newFixture(t)
	s := spec()
	s.NoStats = true
	data, at := testmkv.Write(s)
	for i := 1; i < 100; i++ {
		n := int(at.FirstCluster) + (len(data)-int(at.FirstCluster))*i/100 + i
		p := f.write(t, "short.mkv", data[:min(n, len(data))])
		doc, _, err := f.read(t, p, 0, 0, false)
		if err != nil || !strings.Contains(doc, "track 0 cue 0\n") {
			t.Fatalf("%d of %d bytes: %v\n%s", n, len(data), err, doc)
		}
	}
}

// testdata/subs.mkv is what mkvmerge writes: its index and statistics serve.
func TestSubtitlesByIndexAreTheFullReads(t *testing.T) {
	f := newFixture(t)
	p := filepath.Join(f.td, "subs.mkv")
	for stream := range 3 {
		for _, start := range starts(150) {
			f.same(t, p, stream, start, readByIndex)
		}
		doc := f.same(t, p, stream, 0, readByIndex)
		if n := strings.Count(doc, " --> "); n < 4 {
			t.Errorf("stream %d: %d cues\n%s", stream, n, doc)
		}
	}
	// The sign that stays from 10 s on is read from 35 s: it began within the 30
	// seconds read before the start.
	if doc := f.same(t, p, 0, 35, readByIndex); !strings.Contains(doc, "A sign that stays") || !strings.Contains(doc, "Last") {
		t.Errorf("SubRip from 35 s:\n%s", doc)
	}
}

func TestSubtitlesByIndexOfWrittenFiles(t *testing.T) {
	f := newFixture(t)
	data, _ := testmkv.Write(spec())
	p := f.write(t, "written.mkv", data)
	for stream := range 4 {
		for _, start := range starts(200) {
			f.same(t, p, stream, start, readByIndex)
		}
		if doc := f.same(t, p, stream, 0, readByIndex); strings.Count(doc, " --> ") != 16 {
			t.Errorf("stream %d:\n%s", stream, doc)
		}
	}
}

// Blocks of odd shapes give the same document both ways: empty ones, and ones
// before the start of time - where those have a duration, the libraries say
// when they show, so the file is read through.
func TestSubtitlesByIndexOfOddBlocks(t *testing.T) {
	for name, c := range map[string]struct {
		how    string
		events []testmkv.Event
	}{
		"an empty block after a cue without a duration": {readByIndex,
			[]testmkv.Event{{At: 1000, Text: "a"}, {At: 2000}, {At: 9000, Duration: 100, Text: "c"}}},
		"an empty block with a duration": {readByIndex,
			[]testmkv.Event{{At: 1000, Text: "a"}, {At: 2000, Duration: 500}, {At: 9000, Duration: 100, Text: "c"}}},
		"a block before the start": {readByIndex,
			[]testmkv.Event{{At: -200, Text: "early"}, {At: 6000, Duration: 100, Text: "b"}}},
		"a block before the start with a duration": {readByDemux,
			[]testmkv.Event{{At: -200, Duration: 1000, Text: "early"}, {At: 6000, Duration: 100, Text: "b"}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			s := testmkv.Spec{Seconds: 40, Tracks: []testmkv.Track{
				{Codec: "S_TEXT/UTF8"}, {Codec: "S_TEXT/UTF8", Zlib: true}, {Codec: "S_TEXT/UTF8", Strip: []byte("- ")},
			}}
			for n, track := range s.Tracks {
				for _, e := range c.events {
					e.Track, e.Text = n, string(track.Strip)+e.Text
					s.Events = append(s.Events, e)
				}
			}
			data, _ := testmkv.Write(s)
			p := f.write(t, "odd.mkv", data)
			for stream := range 3 {
				for _, start := range []float64{0, 3, 31, 33, 36, 39, 100} {
					f.same(t, p, stream, start, c.how)
				}
			}
		})
	}
}

// A file whose index does not prove itself is read through, and no line of it
// is lost.
func TestSubtitlesWithoutAProvenIndex(t *testing.T) {
	entry := func(i int, change func(*testmkv.Entry) bool) func(int, *testmkv.Entry) bool {
		return func(k int, e *testmkv.Entry) bool { return k != i || change(e) }
	}
	// Event 9 is the tenth cue of the first track.
	for name, damage := range map[string]func(*testmkv.Spec){
		"a part of the index": func(s *testmkv.Spec) {
			s.Index = entry(9, func(*testmkv.Entry) bool { return false })
		},
		"an index of the start only": func(s *testmkv.Spec) {
			s.Index = func(i int, _ *testmkv.Entry) bool { return s.Events[i].At < 30000 }
		},
		"no index":      func(s *testmkv.Spec) { s.NoIndex = true },
		"no statistics": func(s *testmkv.Spec) { s.NoStats = true },
		"statistics another program copied": func(s *testmkv.Spec) {
			s.App, s.StatsApp = "Lavf61.7.100", "mkvmerge v1.0"
		},
		"older statistics": func(s *testmkv.Spec) { s.StatsDate = "2024-01-01 00:00:00" },
		"an entry beside its block": func(s *testmkv.Spec) {
			s.Index = entry(9, func(e *testmkv.Entry) bool { e.Relative++; return true })
		},
		"an entry in another Cluster": func(s *testmkv.Spec) {
			s.Index = entry(9, func(e *testmkv.Entry) bool { e.Cluster += 11; return true })
		},
		"an entry past the file": func(s *testmkv.Spec) {
			s.Index = entry(9, func(e *testmkv.Entry) bool { e.Cluster = 1 << 62; return true })
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			s := spec()
			damage(&s)
			data, _ := testmkv.Write(s)
			p := f.write(t, "damaged.mkv", data)
			for _, start := range []float64{0, 40, 91, 150, 300} {
				f.same(t, p, 0, start, readByDemux)
			}
			if doc := f.same(t, p, 0, 0, readByDemux); strings.Count(doc, " --> ") != 16 || !strings.Contains(doc, "track 0 cue 9\n") {
				t.Errorf("the whole track:\n%s", doc)
			}
		})
	}
}

func TestSubtitlesOfACutOffFile(t *testing.T) {
	f := newFixture(t)
	data, err := os.ReadFile(filepath.Join(f.td, "subs.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	written, _ := testmkv.Write(spec())
	for name, whole := range map[string][]byte{"subs": data, "written": written} {
		n := len(whole)
		for _, size := range []int{n / 3, n / 2, n * 3 / 4, n - 600, n - 100, n - 7} {
			p := f.write(t, fmt.Sprintf("%s-%d.mkv", name, size), whole[:size])
			for stream := range 3 {
				for _, start := range []float64{0, 45, 130} {
					// Where the cut took only the index's own end or the
					// statistics, the file is read through; where it took
					// neither, the index still serves.
					want, _, wantErr := f.read(t, p, stream, start, false)
					got, _, err := f.read(t, p, stream, start, true)
					if (err == nil) != (wantErr == nil) || got != want {
						t.Errorf("%s of %d bytes, stream %d from %g: %v\n%s\nwant %v\n%s", name, size, stream, start, err, got, wantErr, want)
					}
				}
			}
		}
		// Half a file has neither index nor statistics.
		if _, how, err := f.read(t, filepath.Join(f.tmp, fmt.Sprintf("%s-%d.mkv", name, n/2)), 0, 0, true); err == nil && how != readByDemux {
			t.Errorf("half of %s: read by %q", name, how)
		}
	}
}

// A read through a file gives every text track of it: the other tracks asked
// next are not read again.
func TestSubtitlesKeptFromOneRead(t *testing.T) {
	f := newFixture(t)
	s := spec()
	s.NoStats = true
	data, _ := testmkv.Write(s)
	p := f.write(t, "unindexed.mkv", data)
	fresh := map[int]string{}
	for stream := range 4 {
		fresh[stream], _, _ = f.read(t, p, stream, 0, true)
	}
	f.w.texts = keptTexts{}
	for i, stream := range []int{2, 0, 1, 3, 2} {
		doc, how, err := f.readKeeping(t, p, stream, 0)
		want := readKept
		if i == 0 {
			want = readByDemux
		}
		if err != nil || how != want || doc != fresh[stream] {
			t.Errorf("request %d, stream %d: %v, read by %q want %q\n%s\nwant\n%s", i, stream, err, how, want, doc, fresh[stream])
		}
	}
	// A request from a position reads from there, not from what was kept.
	if _, how, err := f.readKeeping(t, p, 0, 100); err != nil || how != readByDemux {
		t.Errorf("from 100 s: %v, read by %q", err, how)
	}
	// Another file at the same path is another title.
	s.Events[0].Text = "changed"
	data, _ = testmkv.Write(s)
	f.write(t, "unindexed.mkv", data)
	if err := os.Chtimes(p, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if doc, how, err := f.readKeeping(t, p, 0, 0); err != nil || how != readByDemux || !strings.Contains(doc, "changed") {
		t.Errorf("a changed file: %v, read by %q\n%s", err, how, doc)
	}
	// What a muxer of another kind wrote (ffmpeg's: no statistics) is read
	// through.
	if _, how, err := f.read(t, filepath.Join(f.td, "sdr.mkv"), 0, 0, true); err != nil || how != readByDemux {
		t.Errorf("sdr.mkv: %v, read by %q", err, how)
	}
}
