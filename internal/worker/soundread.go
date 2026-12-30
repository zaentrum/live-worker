package worker

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/asticode/go-astiav"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/internal/mkvsub"
	"github.com/zaentrum/live-worker/internal/worker/ffx"
)

// A sound job tells the end of its source from a read that fails: audio that
// ends early is padded with silence, audio that could not be read is not. The
// job fails, and the supervisor tries it again. When every try fails at one
// spot, the source is damaged there: the last try reads on past it, and what it
// could not read is silence. Where it cannot get past (a Matroska file with no
// index, or a source that reads neither sound after the spot nor its own end),
// it fails: silence for all that follows is never answered.
//
// Only what reading the sound meets counts. A seek that fails is answered by
// the seek's caller, which then reads.

// readError is a sound job's read that failed, at the byte at.
type readError struct {
	at  int64
	err error
}

func (e readError) Error() string { return fmt.Sprintf("read at byte %d: %v", e.at, e.err) }
func (e readError) Unwrap() error { return e.err }

// soundRead is how a sound job reads its input.
type soundRead struct {
	// silenceAt is the spot every earlier try failed at (nil: none).
	silenceAt *int64
	// at is where the reading is, end where the job needs no more of it, in
	// seconds of the file's timestamps.
	at, end float64
	// past: the spot was met and no audio read since; step is how far the
	// next seek past it goes; seek says one is due.
	past, seek bool
	// spot is the failed read being got past; resumed: a seek past it was
	// possible.
	spot    readError
	resumed bool
	step    float64
	// silenced: the job read on past the spot.
	silenced bool
	skips    int
	// path is the file read, as the path check resolved it ("": none, such as a
	// rendition).
	path string
	// walk is how the file's index is looked for: what ends the looking, and
	// what it tells of its reads.
	walk mkvsub.Options
	// indexes keeps what was found of files' indexes between jobs (nil: none).
	indexes *indexCache
	// index is where the index behind the media starts (0: there is none),
	// once looked is true: the job looks no more. Until then walked is how far
	// the looking got: no index starts before it.
	index  int64
	walked int64
	looked bool
}

// behindMedia says whether a read that failed at at was of a Matroska file's
// index or what follows it: all of the media lies before.
func (s *soundRead) behindMedia(at int64) bool {
	if s.path == "" {
		return false
	}
	if !s.looked && at >= s.walked {
		s.look(at)
	}
	return s.looked && s.index > 0 && at >= s.index
}

// look finds the index behind the media, as far as it takes to answer for a
// read that failed at at.
func (s *soundRead) look(at int64) {
	f, err := os.Open(s.path)
	if err != nil {
		s.looked = true
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		s.looked = true
		return
	}
	key := indexKey{s.path, st.Size(), st.ModTime().UnixNano()}
	if index, ok := s.indexes.get(key); ok {
		s.index, s.looked = index, true
		return
	}
	index, next, whole := mkvsub.IndexBehindMedia(f, st.Size(), s.walked, at, s.walk)
	switch {
	case whole:
		s.index, s.looked = index, true
		s.indexes.put(key, index)
	case next > 0:
		s.walked = next
	default:
		s.looked = true
	}
}

// indexKey is a file as it was when its index was looked for.
type indexKey struct {
	path        string
	size, mtime int64
}

// maxIndexes bounds the files an indexCache knows.
const maxIndexes = 256

// indexCache keeps, per file, where the index behind its media starts (0: there
// is none), so that the walk to an index no SeekHead names is made once in a
// worker process. It holds whole answers only.
type indexCache struct {
	mu sync.Mutex
	m  map[indexKey]int64
}

func (c *indexCache) get(k indexKey) (int64, bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[k]
	return v, ok
}

func (c *indexCache) put(k indexKey, index int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[indexKey]int64{}
	}
	if _, ok := c.m[k]; !ok && len(c.m) >= maxIndexes {
		for old := range c.m { // any one
			delete(c.m, old)
			break
		}
	}
	c.m[k] = index
}

// maxSkips bounds the failed reads one job reads on from.
const maxSkips = 1000

// listen has the input's failed reads reported to s from here on.
func (in *input) listen(s *soundRead) { in.sound = s }

// failedRead is the read that failed since it was last asked, if one did.
func (in *input) failedRead() (readError, bool) {
	code, pos := ffx.TakeIOError(in.fc)
	return readError{at: pos, err: astiav.Error(code)}, code != 0
}

// skip says whether the job reads on from a read that failed at at.
func (s *soundRead) skip(e readError) bool {
	if s.silenceAt == nil || s.skips >= maxSkips || !(s.past || api.SameSpot(*s.silenceAt, e.at)) {
		return false
	}
	if !s.past {
		s.spot, s.resumed = e, false
	}
	s.skips++
	s.past, s.silenced = true, true
	return true
}

// next is the demuxer's next packet.
func (in *input) next(pkt *astiav.Packet) error {
	s := in.sound
	if s == nil {
		return in.fc.ReadFrame(pkt)
	}
	for {
		if s.seek {
			s.seek = false
			switch {
			case in.seekPast():
				s.resumed = true
			case s.resumed: // the index leads on, but not within the job
				return astiav.ErrEof
			default:
				return s.spot
			}
		}
		ffx.TakeIOError(in.fc) // what a seek met
		err := in.fc.ReadFrame(pkt)
		e, failed := in.failedRead()
		// Behind the media a failed read takes nothing of the sound.
		if failed && s.behindMedia(e.at) {
			failed = false
			if err != nil {
				err = astiav.ErrEof
			}
		}
		if failed {
			if !s.skip(e) {
				pkt.Unref()
				return e
			}
			// A Matroska demuxer does not go on by itself; the others do,
			// with the next sample or packet.
			s.seek = strings.Contains(in.fc.InputFormat().Name(), "matroska")
			if err != nil {
				continue
			}
		}
		if err == nil && pkt.StreamIndex() == in.stream.Index() {
			s.past, s.step = false, 0
			if ts := pkt.Pts(); ts != astiav.NoPtsValue {
				s.at = float64(ts) * in.stream.TimeBase().Float64()
			}
		}
		return err
	}
}

// seekPast seeks to the first place the index has after where the reading is,
// further on each time the spot is met again. false: there is none the job
// needs.
func (in *input) seekPast() bool {
	s := in.sound
	by := in.picture()
	if by == nil {
		by = in.stream
	}
	for {
		target := s.at + s.step + 0.001
		if target > s.end {
			return false
		}
		s.step++
		was := by.Discard()
		by.SetDiscard(astiav.DiscardDefault)
		err := in.fc.SeekFrame(by.Index(), toTB(target, by.TimeBase()), astiav.NewSeekFlags())
		by.SetDiscard(was)
		if err == nil {
			return true
		}
	}
}
