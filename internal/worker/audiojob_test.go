package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/asticode/go-astiav"
)

// Audio that starts an hour in: the silence before it is built as far as the
// segment needs it and no further, and an ended job builds none.
func TestAudioSilenceIsBoundedByTheSegment(t *testing.T) {
	const feedTo = 300 * 1024
	j := newJobState("test", "audio", time.Minute, 5*time.Second)
	a := &audioJob{j: j, ctx: context.Background(), feedTo: feedTo,
		fifo: astiav.AllocAudioFifo(astiav.SampleFormatFltp, 2, 1024), filt: astiav.AllocFrame()}
	defer a.close()
	a.filt.SetNbSamples(1024)
	a.filt.SetSampleFormat(astiav.SampleFormatFltp)
	a.filt.SetChannelLayout(astiav.ChannelLayoutStereo)
	a.filt.SetSampleRate(48000)
	if err := a.filt.AllocBuffer(0); err != nil {
		t.Fatal(err)
	}
	if err := a.place(60*48000, 1024, 0); err != nil {
		t.Fatal(err)
	}
	if got := a.fifo.Size(); got != feedTo {
		t.Errorf("%d samples held for audio that starts 60 s on, want the segment's %d", got, feedTo)
	}
	j.abort("stalled")
	var aborted errAborted
	if err := a.silence(48000); !errors.As(err, &aborted) {
		t.Errorf("silence for an ended job: %v", err)
	}
}
