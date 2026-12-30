package worker

// Looking for an index no SeekHead names costs a read per Cluster: these count
// them.

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/zaentrum/live-worker/internal/mkvsub"
)

// unnamedIndex is a file whose Cues no SeekHead names, and where they start.
func unnamedIndex(t *testing.T, seconds float64) (string, int64) {
	t.Helper()
	path := writeSeekFile(t, t.TempDir(), "f", seekSpec{seconds: seconds, picture: true, padding: 4000, unnamed: true,
		audio: []seekTrack{{clip: "sdr.mp4"}}})
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, int64(bytes.LastIndex(b, []byte{0x1C, 0x53, 0xBB, 0x6B}))
}

// looking is a job's reading of path that counts the reads of its looking.
// From the read after most on (0: never), they are ended as a job's are.
func looking(path string, c *indexCache, most int) (*soundRead, *int) {
	n := new(int)
	return &soundRead{path: path, indexes: c, walk: mkvsub.Options{Check: func() error {
		*n++
		if most > 0 && *n > most {
			return errors.New("the job is over")
		}
		return nil
	}}}, n
}

func TestTheLookForAnIndexGoesNoFurtherThanTheFailedByte(t *testing.T) {
	path, cues := unnamedIndex(t, 48)
	s, all := looking(path, nil, 0)
	if !s.behindMedia(cues) {
		t.Fatal("the index was not found")
	}
	s, n := looking(path, nil, 0)
	if s.behindMedia(cues / 4) {
		t.Fatal("a byte of the media lies behind it")
	}
	first := *n
	if first > *all/2 {
		t.Errorf("%d reads for a byte a quarter in, %d for the whole file", first, *all)
	}
	if s.behindMedia(cues/8) || *n != first {
		t.Errorf("a byte already passed was looked for again: %d reads", *n-first)
	}
	// The job goes on from where it was: only the file's header is read twice.
	if !s.behindMedia(cues) || *n > *all+2 {
		t.Errorf("the index after a look part of the way: %d reads, %d for one look", *n, *all)
	}
}

func TestAFoundIndexIsKeptForTheNextJob(t *testing.T) {
	path, cues := unnamedIndex(t, 48)
	c := &indexCache{}
	// Neither a look that stopped part of the way nor one that was ended says
	// anything to the next job.
	s, _ := looking(path, c, 0)
	s.behindMedia(cues / 4)
	s, _ = looking(path, c, 5)
	if s.behindMedia(cues) {
		t.Fatal("found by a look that was ended")
	}
	s, n := looking(path, c, 0)
	if !s.behindMedia(cues) || *n < 20 {
		t.Fatalf("after looks that did not get there: %d reads", *n)
	}
	s, n = looking(path, c, 0)
	if !s.behindMedia(cues) || *n != 0 {
		t.Errorf("the next job: %d reads, want none", *n)
	}
	if s, _ = looking(path, c, 0); s.behindMedia(cues - 1) {
		t.Error("the byte before the index lies behind it")
	}

	// A file that changed is looked at anew.
	other, moved := unnamedIndex(t, 24)
	b, err := os.ReadFile(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	s, n = looking(path, c, 0)
	if !s.behindMedia(moved) || *n == 0 {
		t.Errorf("the changed file: %d reads", *n)
	}
}

func TestTheKeptIndexesAreBounded(t *testing.T) {
	c := &indexCache{}
	for i := range int64(3 * maxIndexes) {
		c.put(indexKey{size: i}, i)
	}
	if v, ok := c.get(indexKey{size: 3*maxIndexes - 1}); len(c.m) != maxIndexes || !ok || v != 3*maxIndexes-1 {
		t.Errorf("%d files kept, the last one %d, %v", len(c.m), v, ok)
	}
}
