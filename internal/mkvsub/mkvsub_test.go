package mkvsub_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zaentrum/live-worker/internal/mkvsub"
	"github.com/zaentrum/live-worker/internal/testmkv"
)

// spec is a file of 40 s with three subtitle tracks: SubRip, SubRip
// compressed and ASS with its leading bytes stripped.
func spec() testmkv.Spec {
	s := testmkv.Spec{Seconds: 40, Tracks: []testmkv.Track{
		{Codec: "S_TEXT/UTF8"},
		{Codec: "S_TEXT/UTF8", Zlib: true},
		{Codec: "S_TEXT/ASS", Strip: []byte("0,0,Default,,")},
	}}
	for i := range 12 {
		at := int64(500 + 3100*i)
		s.Events = append(s.Events,
			testmkv.Event{Track: 0, At: at, Duration: 2000, Text: fmt.Sprintf("line %d", i)},
			testmkv.Event{Track: 1, At: at + 50, Duration: 1500, Text: fmt.Sprintf("Zeile %d", i)},
			testmkv.Event{Track: 2, At: at + 80, Duration: 900, Text: fmt.Sprintf("0,0,Default,,0,0,0,,sign %d", i)})
	}
	// A block without a duration.
	s.Events = append(s.Events, testmkv.Event{Track: 0, At: 39_000, Text: "last"})
	return s
}

type counted struct {
	r            io.ReaderAt
	reads, bytes atomic.Int64
}

func (c *counted) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.reads.Add(1)
	c.bytes.Add(int64(n))
	return n, err
}

func read(t testing.TB, data []byte, n int) ([]mkvsub.Block, error) {
	t.Helper()
	f, err := mkvsub.Open(bytes.NewReader(data), int64(len(data)), mkvsub.Options{Parallel: 8})
	if err != nil {
		return nil, err
	}
	return f.Blocks(n)
}

// text is the blocks as one string: what a document is made of.
func text(blocks []mkvsub.Block) string {
	var b strings.Builder
	for _, k := range blocks {
		fmt.Fprintf(&b, "%d %v %d %q\n", k.PTS, k.HasPTS, k.Duration, k.Data)
	}
	return b.String()
}

// want is what the events of the n-th track are read as.
func want(s testmkv.Spec, n int) string {
	var b strings.Builder
	for _, e := range s.Events {
		if e.Track == n {
			fmt.Fprintf(&b, "%d true %d %q\n", e.At, e.Duration, e.Text)
		}
	}
	return b.String()
}

func TestBlocks(t *testing.T) {
	s := spec()
	data, _ := testmkv.Write(s)
	f, err := mkvsub.Open(bytes.NewReader(data), int64(len(data)), mkvsub.Options{Parallel: 8})
	if err != nil {
		t.Fatal(err)
	}
	tracks, err := f.Subtitles()
	if err != nil || len(tracks) != 3 || tracks[0].Codec != "subrip" || tracks[2].Codec != "ass" {
		t.Fatalf("tracks %v %v", tracks, err)
	}
	if f.Scale() != 1_000_000 {
		t.Errorf("scale %d", f.Scale())
	}
	for n := range 3 {
		blocks, err := f.Blocks(n)
		if err != nil {
			t.Fatalf("track %d: %v", n, err)
		}
		if got := text(blocks); got != want(s, n) {
			t.Errorf("track %d:\n%s\nwant\n%s", n, got, want(s, n))
		}
		for i := 1; i < len(blocks); i++ {
			if blocks[i].End <= blocks[i-1].End || blocks[i].Cluster < blocks[i-1].Cluster {
				t.Errorf("track %d: blocks out of file order at %d", n, i)
			}
		}
	}
	if _, err := f.Blocks(3); !errors.Is(err, mkvsub.ErrUnproven) {
		t.Errorf("a fourth track: %v", err)
	}
}

// Statistics mkvpropedit added to a file mkvmerge wrote are the file's.
func TestStatisticsAddedLater(t *testing.T) {
	s := spec()
	s.StatsApp = "mkvpropedit v1.0"
	data, _ := testmkv.Write(s)
	if blocks, err := read(t, data, 0); err != nil || text(blocks) != want(s, 0) {
		t.Fatalf("%v", err)
	}
}

// Whatever leaves it open that the index names every block ends in
// ErrUnproven, never in a shorter list.
func TestUnproven(t *testing.T) {
	// The fourth event of track 0.
	const victim = 9
	change := func(fn func(e *testmkv.Entry)) func(s *testmkv.Spec) {
		return func(s *testmkv.Spec) {
			s.Index = func(i int, e *testmkv.Entry) bool {
				if i == victim {
					fn(e)
				}
				return true
			}
		}
	}
	for name, edit := range map[string]func(s *testmkv.Spec){
		"no index": func(s *testmkv.Spec) { s.NoIndex = true },
		"one block not indexed": func(s *testmkv.Spec) {
			s.Index = func(i int, _ *testmkv.Entry) bool { return i != victim }
		},
		"the index ends half way": func(s *testmkv.Spec) {
			s.Index = func(i int, _ *testmkv.Entry) bool { return i < 18 }
		},
		"no statistics":                   func(s *testmkv.Spec) { s.NoStats = true },
		"statistics another wrote":        func(s *testmkv.Spec) { s.App, s.StatsApp = "Lavf61.7.100", "mkvmerge v1.0" },
		"mkvpropedit on another's file":   func(s *testmkv.Spec) { s.App, s.StatsApp = "Lavf61.7.100", "mkvpropedit v1.0" },
		"older statistics":                func(s *testmkv.Spec) { s.StatsDate = "2024-01-01 00:00:00" },
		"fewer blocks in the statistics":  func(s *testmkv.Spec) { s.Frames = func(_, n int) int { return n - 1 } },
		"more blocks in the statistics":   func(s *testmkv.Spec) { s.Frames = func(_, n int) int { return n + 1 } },
		"an entry one byte off":           change(func(e *testmkv.Entry) { e.Relative++ }),
		"an entry past its Cluster":       change(func(e *testmkv.Entry) { e.Relative += 1 << 20 }),
		"an entry past the file":          change(func(e *testmkv.Entry) { e.Cluster += 1 << 40 }),
		"an entry at no Cluster":          change(func(e *testmkv.Entry) { e.Cluster += 3 }),
		"an entry without the place":      change(func(e *testmkv.Entry) { e.Relative = 0 }),
		"an entry of another track":       change(func(e *testmkv.Entry) { e.Track = 3 }),
		"an entry that names a huge size": change(func(e *testmkv.Entry) { e.Relative = 1<<64 - 1 }),
		"a track's entry twice, one not at all": func(s *testmkv.Spec) {
			var first testmkv.Entry
			s.Index = func(i int, e *testmkv.Entry) bool {
				if i == 0 {
					first = *e
				}
				if i == victim {
					*e = first
				}
				return true
			}
		},
	} {
		s := spec()
		edit(&s)
		data, _ := testmkv.Write(s)
		blocks, err := read(t, data, 0)
		if !errors.Is(err, mkvsub.ErrUnproven) {
			t.Errorf("%s: %d blocks, %v", name, len(blocks), err)
		}
	}
}

// An entry that leads to another track's block is not the track's, even when
// that block holds as many bytes and the sums still agree.
func TestEntryAtAnotherTracksBlock(t *testing.T) {
	s := testmkv.Spec{Seconds: 2, Tracks: []testmkv.Track{{Codec: "S_TEXT/UTF8"}, {Codec: "S_TEXT/UTF8"}},
		Events: []testmkv.Event{{Track: 0, At: 500, Duration: 100, Text: "ours"}, {Track: 1, At: 700, Duration: 100, Text: "else"}}}
	_, l := testmkv.Write(s)
	s.Index = func(i int, e *testmkv.Entry) bool {
		if i == 0 {
			// A Cluster's id and size are 4+8 bytes.
			e.Relative = uint64(l.Blocks[1] - l.Clusters[1] - 12)
		}
		return true
	}
	data, _ := testmkv.Write(s)
	if blocks, err := read(t, data, 0); !errors.Is(err, mkvsub.ErrUnproven) {
		t.Fatalf("%q, %v", lines(blocks), err)
	}
}

// The smallest track entry or content encoding is two bytes, and 16 MB of
// Tracks hold millions of them: past a count, the file is read whole instead,
// and no more of them is kept.
func TestTooManyTracksOrEncodings(t *testing.T) {
	el, uintEl := testmkv.El, testmkv.Uint
	file := func(entries ...[]byte) []byte {
		head := el(0x1A45DFA3, el(0x4282, []byte("matroska")))
		return append(head, el(0x18538067, el(0x1654AE6B, entries...))...)
	}
	sub := func(extra ...[]byte) []byte {
		return el(0xAE, append([][]byte{uintEl(0xD7, 1), uintEl(0x83, 17), el(0x86, []byte("S_TEXT/UTF8"))}, extra...)...)
	}
	entries := func(n int) []byte { return file(sub(), bytes.Repeat([]byte{0xAE, 0x80}, n-1)) }
	encodings := func(n int) []byte { return file(sub(el(0x6D80, bytes.Repeat([]byte{0x62, 0x40, 0x80}, n)))) }
	open := func(data []byte) error {
		_, err := mkvsub.Open(bytes.NewReader(data), int64(len(data)), mkvsub.Options{})
		return err
	}
	for name, data := range map[string][]byte{"512 track entries": entries(512), "8 encodings": encodings(8)} {
		if err := open(data); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, data := range map[string][]byte{
		"513 track entries": entries(513), "a million track entries": entries(1 << 20),
		"9 encodings": encodings(9), "a million encodings": encodings(1 << 20),
	} {
		if err := open(data); !errors.Is(err, mkvsub.ErrUnproven) {
			t.Errorf("%s: %v, want ErrUnproven", name, err)
		}
	}
}

// A file cut off anywhere is read whole or not by the index; the index is at
// its end here.
func TestCutOff(t *testing.T) {
	s := spec()
	data, l := testmkv.Write(s)
	for _, n := range []int64{0, 1, 10, 100, l.FirstCluster, l.Blocks[0] + 3, l.Cues - 1, l.Cues + 5, int64(len(data)) - 1} {
		cut := data[:n]
		if _, err := read(t, cut, 0); !errors.Is(err, mkvsub.ErrUnproven) {
			t.Errorf("cut at %d of %d: %v", n, len(data), err)
		}
	}
}

// lines are what the blocks say, their times left out.
func lines(blocks []mkvsub.Block) string {
	var b strings.Builder
	for _, k := range blocks {
		fmt.Fprintf(&b, "%q\n", k.Data)
	}
	return b.String()
}

// Every byte of the header, of the first Cluster's head and from the index on,
// turned over: all the blocks of a track come out, or none do. (A damaged
// header may name another track the first; the worker holds the tracks
// against the libraries' streams.)
func TestDamagedBytes(t *testing.T) {
	s := spec()
	data, l := testmkv.Write(s)
	whole := map[string]bool{}
	for n := range 3 {
		blocks, err := read(t, data, n)
		if err != nil {
			t.Fatal(err)
		}
		whole[lines(blocks)] = true
	}
	turn := func(at int64) {
		damaged := bytes.Clone(data)
		damaged[at] ^= 0x5A
		blocks, err := read(t, damaged, 0)
		if err == nil && !whole[lines(blocks)] {
			t.Errorf("byte %d turned: %d blocks, no track's:\n%s", at, len(blocks), lines(blocks))
		}
	}
	for at := int64(0); at < l.FirstCluster+40; at++ {
		turn(at)
	}
	for at := l.Cues; at < int64(len(data)); at++ {
		turn(at)
	}
}

// By the index a small part of the file is read.
func TestBytesRead(t *testing.T) {
	s := spec()
	s.Seconds, s.Rate = 300, 48000
	data, _ := testmkv.Write(s)
	c := &counted{r: bytes.NewReader(data)}
	f, err := mkvsub.Open(c, int64(len(data)), mkvsub.Options{Parallel: 8})
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := f.Blocks(0)
	if err != nil || text(blocks) != want(s, 0) {
		t.Fatalf("%v", err)
	}
	t.Logf("%d of %d bytes in %d reads for %d blocks", c.bytes.Load(), len(data), c.reads.Load(), len(blocks))
	if c.bytes.Load() > int64(len(data))/100 {
		t.Errorf("%d of %d bytes read", c.bytes.Load(), len(data))
	}
	if c.reads.Load() > int64(3*len(blocks)+10) {
		t.Errorf("%d reads for %d blocks", c.reads.Load(), len(blocks))
	}
}

// The job's end stops the reading, and is told as it is.
func TestCheck(t *testing.T) {
	s := spec()
	data, _ := testmkv.Write(s)
	stop := errors.New("stop")
	for _, after := range []int64{0, 3, 8} {
		var n atomic.Int64
		c := &counted{r: bytes.NewReader(data)}
		f, err := mkvsub.Open(c, int64(len(data)), mkvsub.Options{Parallel: 4, Check: func() error {
			if n.Add(1) > after {
				return stop
			}
			return nil
		}})
		if err == nil {
			_, err = f.Blocks(0)
		}
		if !errors.Is(err, stop) || errors.Is(err, mkvsub.ErrUnproven) {
			t.Errorf("after %d reads: %v", after, err)
		}
		if c.reads.Load() > after {
			t.Errorf("after %d reads: %d were made", after, c.reads.Load())
		}
	}
}

func FuzzBlocks(f *testing.F) {
	for _, s := range []testmkv.Spec{spec(), {Seconds: 1, Tracks: []testmkv.Track{{Codec: "S_TEXT/UTF8"}},
		Events: []testmkv.Event{{At: 100, Duration: 500, Text: "a"}}}} {
		s.Rate = 100
		data, _ := testmkv.Write(s)
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		for n := range 3 {
			_, err := read(t, data, n)
			if err != nil && !errors.Is(err, mkvsub.ErrUnproven) {
				t.Fatalf("%v", err)
			}
		}
	})
}
