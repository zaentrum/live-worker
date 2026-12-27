package worker

import (
	"bytes"
	"context"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/internal/testpkg"
)

// reused compares jobs on one worker, which reuses its input, with what a
// worker that has run nothing answers: by the track, or where that fails (audio
// that starts later), the new way. Decoders are not reused, so that only the
// input's state differs: a decoder carries state from job to job.
type reused struct {
	t       *testing.T
	dir     string
	path    string
	seconds float64
	r       *seekRig
}

func newReused(t *testing.T, spec seekSpec) *reused {
	t.Helper()
	dir := t.TempDir()
	u := &reused{t: t, dir: dir, path: writeSeekFile(t, dir, "f", spec), seconds: spec.seconds}
	u.r = u.rig()
	return u
}

func (u *reused) rig() *seekRig {
	r := newSeekRig(u.t, u.dir)
	r.w.decoders.max = 0
	return r
}

func (u *reused) job(n, stream int, at float64) {
	u.t.Helper()
	got := u.r.audioAt(u.path, stream, at, u.seconds)
	var want []byte
	byTrack(func() { want = u.rig().audioAt(u.path, stream, at, u.seconds) })
	if failed(want) {
		want = u.rig().audioAt(u.path, stream, at, u.seconds)
	}
	switch {
	case failed(got):
		u.t.Errorf("job %d, stream %d at %v s: %.200s", n, stream, at, got)
	case !bytes.Equal(got, want):
		u.t.Errorf("job %d, stream %d at %v s differs on the reused input", n, stream, at)
	}
}

// A segment far into the file and then an earlier one, on the same input: what
// the first one's read left behind changes nothing.
func TestAudioSeekBackOnAReusedInput(t *testing.T) {
	type job struct {
		stream int
		at     float64
	}
	one := func(at ...float64) (jobs []job) {
		for _, a := range at {
			jobs = append(jobs, job{0, a})
		}
		return jobs
	}
	spec := func(cueEvery int, tracks ...seekTrack) seekSpec {
		return seekSpec{seconds: 300, picture: true, padding: 1000, cueEvery: cueEvery, audio: tracks}
	}
	behind := seekTrack{clip: "sdr.mp4", ahead: -10}
	second := func(tr seekTrack) seekSpec { tr.clip = "tone44.m4a"; return spec(0, ac3, tr) }
	both := []job{{0, 150}, {0, 0}, {1, 150}, {1, 0}, {0, 6}}
	for _, c := range []struct {
		name string
		spec seekSpec
		jobs []job
	}{
		{"audio 6 s after its picture", spec(0, seekTrack{clip: "sdr.mp4", ahead: -6}), one(150, 0, 6)},
		{"audio 10 s after its picture", spec(0, behind), one(150, 0, 6)},
		// Cues 90 s apart: at some places the index does not reach.
		{"cues 90 s apart, back to the start", spec(45, behind), one(96, 78, 0)},
		{"cues 90 s apart, back past a cue", spec(45, behind), one(264, 162, 144)},
		{"a second track 25 s before its picture", second(seekTrack{ahead: 25}), both},
		{"a second track 6 s before its picture", second(seekTrack{ahead: 6}), both},
		{"a second track that starts late", second(seekTrack{from: 20}), both},
		{"a late track after another one's job", second(seekTrack{from: 60}), []job{{0, 0}, {1, 0}, {1, 150}, {1, 6}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := newReused(t, c.spec)
			for n, j := range c.jobs {
				u.job(n, j.stream, j.at)
			}
		})
	}
}

// A subtitle read moves its input about and reads every stream of it, which
// would leave holes in the audio's index: it has an input of its own, and the
// next audio job takes the one the audio job before left.
func TestSubtitleReadKeepsItsInputToItself(t *testing.T) {
	td, err := testpkg.Testdata()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(td, "sdr.mkv")
	r := newSeekRig(t, td)
	r.w.decoders.max = 0
	if got := r.audioAt(path, 0, 6, 13); failed(got) {
		t.Fatalf("%s", got)
	}
	pooled := slices.Clone(r.w.inputs.idle[path])
	if len(pooled) != 1 {
		t.Fatalf("the pool holds %d inputs after an audio job", len(pooled))
	}
	// From the start and, past the 30 s read before it, after a seek.
	for _, start := range []float64{0, 40} {
		if _, err := r.c.Subtitle(context.Background(), api.SubtitleRequest{Source: api.Source{Path: path}, StartSec: start}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(r.w.inputs.idle[path], pooled) {
			t.Fatalf("after a subtitle read from %v s the pool holds another input", start)
		}
	}
	if got, want := r.audioAt(path, 0, 0, 13), newSeekRig(t, td).audioAt(path, 0, 0, 13); failed(got) || !bytes.Equal(got, want) {
		t.Errorf("the audio job after the subtitle reads differs from a fresh worker's: %.100s", got)
	}
}

// The same over eight layouts and jobs in a random order.
func TestAudioSeekRandomJobsOnAReusedInput(t *testing.T) {
	const seconds = 200
	spec := func(f func(*seekSpec), tracks ...seekTrack) seekSpec {
		s := seekSpec{seconds: seconds, picture: true, padding: 1000, audio: tracks}
		if f != nil {
			f(&s)
		}
		return s
	}
	for _, c := range []struct {
		name string
		spec seekSpec
	}{
		{"plain", spec(nil, ac3)},
		{"a gap in the audio", spec(nil, seekTrack{clip: "sdr.mp4", gap: [2]float64{40, 130}})},
		{"audio 150 s before its picture", spec(nil, seekTrack{clip: "sdr.mp4", ahead: 150})},
		{"audio ends early", spec(nil, seekTrack{clip: "sdr.mp4", to: 60})},
		{"one cue", spec(func(s *seekSpec) { s.cueEvery = 1 << 20 }, ac3)},
		{"audio starts late", spec(nil, seekTrack{clip: "sdr.mp4", from: 110})},
		{"no index", spec(func(s *seekSpec) { s.noIndex = true }, ac3)},
		{"two audio tracks", spec(nil, ac3, seekTrack{clip: "tone44.m4a", ahead: 25})},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := newReused(t, c.spec)
			rnd := rand.New(rand.NewSource(7))
			for n := range 12 {
				at := float64(6 * rnd.Intn(33))
				if n%4 == 3 {
					at = 0
				}
				u.job(n, rnd.Intn(len(c.spec.audio)), at)
			}
		})
	}
}
