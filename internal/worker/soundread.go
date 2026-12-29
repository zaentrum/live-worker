package worker

import (
	"fmt"
	"strings"

	"github.com/asticode/go-astiav"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/internal/worker/ffx"
)

// A sound job tells the end of its source from a read that fails: audio that
// ends early is padded with silence, audio that could not be read is not. The
// job fails, and the supervisor tries it again. When every try fails at one
// spot, the source is damaged there: the last try reads on past it, and what it
// could not read is silence.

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
	step       float64
	// silenced: the job read on past the spot.
	silenced bool
	skips    int
}

// maxSkips bounds the failed reads one job reads on from.
const maxSkips = 1000

// listen has the input's failed reads reported to s from here on; what opening
// the input met is left to the open.
func (in *input) listen(s *soundRead) {
	in.sound = s
	if s != nil {
		ffx.TakeIOError(in.fc)
	}
}

// failedRead is the read that failed since it was last asked, if one did.
func (in *input) failedRead() (readError, bool) {
	code, pos := ffx.TakeIOError(in.fc)
	return readError{at: pos, err: astiav.Error(code)}, code != 0
}

// skip says whether the job reads on from a read that failed at at.
func (s *soundRead) skip(at int64) bool {
	if s.silenceAt == nil || s.skips >= maxSkips || !(s.past || api.SameSpot(*s.silenceAt, at)) {
		return false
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
			if !in.seekPast() {
				return astiav.ErrEof
			}
		}
		// What a seek could not read.
		if e, failed := in.failedRead(); failed && !s.skip(e.at) {
			return e
		}
		err := in.fc.ReadFrame(pkt)
		if e, failed := in.failedRead(); failed {
			if !s.skip(e.at) {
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
		in.failedRead()
	}
}
