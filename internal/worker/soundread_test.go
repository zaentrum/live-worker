package worker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asticode/go-astiav"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/client"
	"github.com/zaentrum/live-worker/internal/supervisor"
	"github.com/zaentrum/live-worker/internal/testpkg"
)

// The read failures of these tests are a storage's, made in a real worker
// process: the test binary run as a slot, whose libraries read the source
// through a reader that fails where it is told to.

const failingSlotEnv = "LIVE_WORKER_FAILING_SLOT"

// readFault is what a failing slot reads and where it fails.
type readFault struct {
	Path     string
	At, Size int64 // the bytes that cannot be read (Size 0: none)
	// Once names a file: the first process to meet the spot makes it, and
	// from then on the spot reads.
	Once string
}

// open has fc read the fault's file through a reader that fails.
func (f readFault) open(fc *astiav.FormatContext) {
	file, err := os.Open(f.Path)
	if err != nil {
		log.Fatal(err)
	}
	failed := false
	pb, err := astiav.AllocIOContext(32<<10, false, func(b []byte) (int, error) {
		pos, _ := file.Seek(0, io.SeekCurrent)
		if f.Size > 0 && pos < f.At+f.Size && pos+int64(len(b)) > f.At {
			switch {
			case pos < f.At:
				b = b[:f.At-pos]
			case f.Once == "":
				return 0, astiav.ErrEio
			case !failed:
				if m, err := os.OpenFile(f.Once, os.O_CREATE|os.O_EXCL, 0o600); err == nil {
					m.Close()
					failed = true
					return 0, astiav.ErrEio
				}
			}
		}
		n, err := file.Read(b)
		if errors.Is(err, io.EOF) {
			return 0, astiav.ErrEof
		}
		return n, err
	}, func(offset int64, whence int) (int64, error) {
		if whence&0x10000 != 0 { // AVSEEK_SIZE
			st, err := file.Stat()
			if err != nil {
				return 0, err
			}
			return st.Size(), nil
		}
		return file.Seek(offset, whence&3)
	}, nil)
	if err != nil {
		log.Fatal(err)
	}
	fc.SetPb(pb)
}

// failingSlot is a worker process as the supervisor starts one.
func failingSlot() {
	fs := flag.NewFlagSet("slot", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	socket, roots, id := "", "", ""
	for i := 1; i+1 < len(os.Args); i += 2 {
		switch os.Args[i] {
		case "-socket":
			socket = os.Args[i+1]
		case "-roots":
			roots = os.Args[i+1]
		case "-id":
			id = os.Args[i+1]
		}
	}
	var fault readFault
	if err := json.Unmarshal([]byte(os.Getenv(failingSlotEnv)), &fault); err != nil {
		log.Fatal(err)
	}
	setupFFmpegLog("quiet")
	w, err := newWorker(Config{ID: id, HW: "none", Roots: filepath.SplitList(roots), Stall: 30 * time.Second,
		EncodeThreads: 2, DecodeThreads: 2})
	if err != nil {
		log.Fatal(err)
	}
	w.beforeOpen = fault.open
	ln, err := net.Listen("unix", socket)
	if err != nil {
		log.Fatal(err)
	}
	go orphaned(os.Getppid())
	log.Fatal(http.Serve(ln, w.routes()))
}

// supervised is a supervisor of one failing slot over the file's folder.
func supervised(t *testing.T, fault readFault, tweak ...func(*supervisor.Config)) *client.Client {
	t.Helper()
	b, err := json.Marshal(fault)
	if err != nil {
		t.Fatal(err)
	}
	cfg := supervisor.Config{
		MediaRoots: []string{filepath.Dir(fault.Path)}, CPUSlots: 1, HW: "none",
		SlotBin: os.Args[0], SlotEnv: []string{failingSlotEnv + "=" + string(b)}, Log: io.Discard,
		Deadline: 2 * time.Minute, AttemptTimeout: time.Minute, ShutdownGrace: time.Second,
	}
	for _, f := range tweak {
		f(&cfg)
	}
	s, err := supervisor.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return client.New(srv.URL, "", nil)
}

const soundSeconds = 48

// soundFile writes a Matroska file of soundSeconds of picture and of sound up
// to soundTo (0: all of it), and says which byte lies at the time at, about:
// the picture's filler makes the bytes even over the time.
func soundFile(t *testing.T, soundTo, at float64) (path string, offset int64) {
	t.Helper()
	path = writeSeekFile(t, t.TempDir(), "f", seekSpec{seconds: soundSeconds, picture: true, padding: 4000,
		audio: []seekTrack{{clip: "sdr.mp4", to: soundTo}}})
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, int64(at / soundSeconds * float64(st.Size()))
}

// sound is the 6-s audio segment from start.
func sound(t *testing.T, c *client.Client, path string, start float64) *client.Output {
	t.Helper()
	o, err := trySound(c, path, start)
	if err != nil {
		t.Fatalf("segment at %v s: %v", start, err)
	}
	return o
}

func trySound(c *client.Client, path string, start float64) (*client.Output, error) {
	return c.Segment(context.Background(), api.Request{Source: api.Source{Path: path}, Track: api.TrackAudio,
		Audio:      &api.Audio{BitrateKbps: 128},
		Segment:    &api.Segment{Index: int(start / 6), Start: start, End: start + 6},
		DeadlineMs: 120000})
}

// levels is the loudest sample of every decoded AAC frame of a segment.
func levels(t *testing.T, o *client.Output) []float64 {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(p, append(bytes.Clone(o.Init), o.Fragment...), 0o644); err != nil {
		t.Fatal(err)
	}
	fc := astiav.AllocFormatContext()
	defer fc.Free()
	if err := fc.OpenInput(p, nil, nil); err != nil {
		t.Fatal(err)
	}
	defer fc.CloseInput()
	cc := astiav.AllocCodecContext(astiav.FindDecoder(astiav.CodecIDAac))
	defer cc.Free()
	if err := fc.Streams()[0].CodecParameters().ToCodecContext(cc); err != nil {
		t.Fatal(err)
	}
	if err := cc.Open(astiav.FindDecoder(astiav.CodecIDAac), nil); err != nil {
		t.Fatal(err)
	}
	pkt, frame := astiav.AllocPacket(), astiav.AllocFrame()
	defer pkt.Free()
	defer frame.Free()
	var out []float64
	for fc.ReadFrame(pkt) == nil {
		if err := cc.SendPacket(pkt); err != nil {
			t.Fatal(err)
		}
		pkt.Unref()
		for cc.ReceiveFrame(frame) == nil {
			b, err := frame.Data().Bytes(1)
			if err != nil {
				t.Fatal(err)
			}
			most := 0.0
			for i := 0; i+4 <= len(b); i += 4 {
				most = max(most, math.Abs(float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i:])))))
			}
			out = append(out, most)
			frame.Unref()
		}
	}
	return out
}

// silent is how many seconds of a segment hold no sound (the tones are at
// 0.1 and more).
func silent(t *testing.T, o *client.Output) float64 {
	n := 0
	for _, v := range levels(t, o) {
		if v < 0.02 {
			n++
		}
	}
	return float64(n) * 1024 / 48000
}

// A read that fails once in the middle of a segment is not the file's end: the
// job is tried again, and the answer is that of a source that does not fail.
func TestASoundReadThatFailsOnceIsTriedAgain(t *testing.T) {
	path, at := soundFile(t, 0, 21)
	want := sound(t, supervised(t, readFault{Path: path}), path, 18)
	once := filepath.Join(t.TempDir(), "failed")
	got := sound(t, supervised(t, readFault{Path: path, At: at, Size: 4 << 10, Once: once}), path, 18)
	if _, err := os.Stat(once); err != nil {
		t.Fatalf("the read did not fail: %v", err)
	}
	if !bytes.Equal(got.Fragment, want.Fragment) {
		t.Errorf("the segment differs from that of a source that does not fail (%d and %d bytes, %.2f s silent)",
			len(got.Fragment), len(want.Fragment), silent(t, got))
	}
	if got.Attempts != 2 || got.Result.Note != "" {
		t.Errorf("%d attempts, note %q", got.Attempts, got.Result.Note)
	}
}

// A file damaged at one spot keeps playing: the spot is silence after every try
// failed at it, the segment's sound on both sides of it is there, and the
// segments before and after are whole.
func TestASoundSpotThatAlwaysFailsIsSilence(t *testing.T) {
	path, at := soundFile(t, 0, 21)
	whole := supervised(t, readFault{Path: path})
	damaged := supervised(t, readFault{Path: path, At: at, Size: 4 << 10})
	for _, start := range []float64{12, 18, 24, 30} {
		want, got := sound(t, whole, path, start), sound(t, damaged, path, start)
		s := silent(t, got)
		if start == 18 {
			l := levels(t, got)
			if s == 0 || s > 2.5 || l[2] < 0.02 || l[len(l)-3] < 0.02 {
				t.Errorf("the damaged segment: %.2f s silent, %.3f at its start, %.3f at its end", s, l[2], l[len(l)-3])
			}
			if got.Attempts != 3 || got.Result.Note == "" {
				t.Errorf("the damaged segment: %d attempts, note %q", got.Attempts, got.Result.Note)
			}
			continue
		}
		if s != 0 || got.Result.Frames != want.Result.Frames {
			t.Errorf("segment at %v s: %.2f s silent, %d frames, want %d", start, s, got.Result.Frames, want.Result.Frames)
		}
		wl := levels(t, want)
		for i, v := range levels(t, got) {
			if w := wl[i]; math.Abs(v-w) > 0.1 {
				t.Errorf("segment at %v s, frame %d: level %.3f, want %.3f", start, i, v, w)
				break
			}
		}
	}
}

// A sound track shorter than the picture is padded with silence, at once.
func TestASoundTrackThatEndsEarlyIsPadded(t *testing.T) {
	path, _ := soundFile(t, 21, 0)
	c := supervised(t, readFault{Path: path})
	for start, want := range map[float64]float64{18: 3, 24: 6} {
		got := sound(t, c, path, start)
		if s := silent(t, got); math.Abs(s-want) > 0.1 || got.Attempts != 1 || got.Result.Note != "" {
			t.Errorf("segment at %v s: %.2f s silent, want %v; %d attempts, note %q", start, s, want, got.Attempts, got.Result.Note)
		}
	}
}

// An MP4's demuxer goes on by itself past a sample it cannot read: the same
// holds for it, with no seek.
func TestASoundSpotOfAnMP4ThatAlwaysFailsIsSilence(t *testing.T) {
	td, err := testpkg.Testdata()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(td, "sdr.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "f.mp4")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	got := sound(t, supervised(t, readFault{Path: path, At: int64(len(b) * 7 / 10), Size: 4 << 10}), path, 6)
	l, s := levels(t, got), silent(t, got)
	if s == 0 || s > 2.5 || l[2] < 0.02 || l[len(l)-3] < 0.02 || got.Attempts != 3 || got.Result.Note == "" {
		t.Errorf("%.2f s silent, %.3f at the start, %.3f at the end; %d attempts, note %q", s, l[2], l[len(l)-3], got.Attempts, got.Result.Note)
	}
}

// A worker process answers a sound job whose read fails with a failure to try
// again, and with silence only for the spot the earlier tries failed at.
func TestASoundReadThatFailsIsAFailedJob(t *testing.T) {
	path, at := soundFile(t, 0, 21)
	r := newSeekRig(t, filepath.Dir(path))
	r.w.beforeOpen = readFault{Path: path, At: at, Size: 4 << 10}.open
	for _, silenceAt := range []*int64{nil, new(int64)} {
		_, err := r.c.Segment(context.Background(), api.Request{Source: api.Source{Path: path}, Track: api.TrackAudio,
			Segment: &api.Segment{Index: 3, Start: 18, End: 24}, SilenceAt: silenceAt})
		var e *client.Error
		if !errors.As(err, &e) || e.Class() != api.ClassInternal || !api.Retryable(e.Class()) {
			t.Errorf("silence at %v: %v", silenceAt, err)
		}
	}
}

// Without an index there is no getting past a spot: what lies behind it fails,
// rather than being answered with silence. Those failures count against the
// source, as a storage's would.
func TestASoundSpotOfAFileWithNoIndexIsNotSilenceForAllThatFollows(t *testing.T) {
	path := writeSeekFile(t, t.TempDir(), "f", seekSpec{seconds: soundSeconds, picture: true, padding: 4000, noIndex: true,
		audio: []seekTrack{{clip: "sdr.mp4"}}})
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	c := supervised(t, readFault{Path: path, At: st.Size() * 9 / soundSeconds, Size: 4 << 10})
	if s := silent(t, sound(t, c, path, 0)); s != 0 {
		t.Errorf("the segment before the spot: %.2f s silent", s)
	}
	for _, start := range []float64{12, 18, 24} {
		o, err := trySound(c, path, start)
		if client.ClassOf(err) != api.ClassInternal {
			silence := -1.0
			if err == nil {
				silence = silent(t, o)
			}
			t.Errorf("segment at %v s: %v, %.2f s silent; want a failure", start, err, silence)
		}
	}
	if _, err := trySound(c, path, 36); client.ClassOf(err) != api.ClassCircuit {
		t.Errorf("after three failed segments: %v, want the circuit open", err)
	}
}

// fastStart writes sdr.mp4 the times over as an MP4 with its header (moov) in
// front, the sound up to soundTo seconds (0: all of it). spot says which bytes
// hold the sound from from seconds to the sound's end.
func fastStart(t *testing.T, times int, soundTo, from float64) (path string, spot, size int64) {
	t.Helper()
	td, err := testpkg.Testdata()
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "f.mp4")
	out, err := astiav.AllocOutputFormatContext(nil, "mp4", path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Free()
	pb, err := astiav.OpenIOContext(path, astiav.NewIOContextFlags(astiav.IOContextFlagWrite), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	out.SetPb(pb)
	pkt := astiav.AllocPacket()
	defer pkt.Free()
	for n := range times {
		fc := astiav.AllocFormatContext()
		if err := fc.OpenInput(filepath.Join(td, "sdr.mp4"), nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := fc.FindStreamInfo(nil); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			for _, s := range fc.Streams() {
				to := out.NewStream(nil)
				if err := s.CodecParameters().Copy(to.CodecParameters()); err != nil {
					t.Fatal(err)
				}
				to.CodecParameters().SetCodecTag(0)
				to.SetTimeBase(s.TimeBase())
			}
			opts := astiav.NewDictionary()
			defer opts.Free()
			_ = opts.Set("movflags", "faststart", 0)
			if err := out.WriteHeader(opts); err != nil {
				t.Fatal(err)
			}
		}
		for fc.ReadFrame(pkt) == nil {
			in, to := fc.Streams()[pkt.StreamIndex()], out.Streams()[pkt.StreamIndex()]
			at := float64(n)*13 + float64(pkt.Pts())*in.TimeBase().Float64()
			if soundTo > 0 && at >= soundTo && in.CodecParameters().MediaType() == astiav.MediaTypeAudio {
				pkt.Unref()
				continue
			}
			pkt.RescaleTs(in.TimeBase(), to.TimeBase())
			shift := toTB(float64(n)*13, to.TimeBase())
			pkt.SetPts(pkt.Pts() + shift)
			pkt.SetDts(pkt.Dts() + shift)
			pkt.SetPos(-1)
			if err := out.WriteInterleavedFrame(pkt); err != nil {
				t.Fatal(err)
			}
		}
		fc.CloseInput()
		fc.Free()
	}
	if err := out.WriteTrailer(); err != nil {
		t.Fatal(err)
	}
	if err := pb.Close(); err != nil {
		t.Fatal(err)
	}

	fc := astiav.AllocFormatContext()
	defer fc.Free()
	if err := fc.OpenInput(path, nil, nil); err != nil {
		t.Fatal(err)
	}
	defer fc.CloseInput()
	var first, end int64
	for fc.ReadFrame(pkt) == nil {
		s := fc.Streams()[pkt.StreamIndex()]
		if s.CodecParameters().MediaType() == astiav.MediaTypeAudio && float64(pkt.Pts())*s.TimeBase().Float64() >= from {
			if first == 0 {
				first = pkt.Pos()
			}
			end = pkt.Pos() + int64(pkt.Size())
		}
		pkt.Unref()
	}
	return path, first, end - first
}

// A source that reads nothing from a point on, to its end, is away from there:
// a faststart MP4, which still opens, is not answered with silence, and its
// failed segments open the circuit.
func TestASoundSourceThatFailsFromAPointOnIsNotSilence(t *testing.T) {
	path, at, _ := fastStart(t, 2, 0, 8)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	c := supervised(t, readFault{Path: path, At: at, Size: st.Size()})
	if s := silent(t, sound(t, c, path, 0)); s != 0 {
		t.Errorf("the segment before the spot: %.2f s silent", s)
	}
	for _, start := range []float64{6, 12, 18} {
		o, err := trySound(c, path, start)
		if client.ClassOf(err) != api.ClassInternal {
			silence := -1.0
			if err == nil {
				silence = silent(t, o)
			}
			t.Errorf("segment at %v s: %v, %.2f s silent; want a failure", start, err, silence)
		}
	}
	if _, err := trySound(c, path, 0.5); client.ClassOf(err) != api.ClassCircuit {
		t.Errorf("after three failed segments: %v, want the circuit open", err)
	}
}

// A spot that takes the last of the sound, in a file that reads at its end, is
// a damaged file and no dead source: it is silence.
func TestASoundSpotAtTheSoundsEndIsSilence(t *testing.T) {
	path, at, size := fastStart(t, 1, 9, 8)
	got := sound(t, supervised(t, readFault{Path: path, At: at, Size: size}), path, 6)
	if s := silent(t, got); s < 3.5 || s > 4.5 || got.Attempts != 3 || got.Result.Note == "" {
		t.Errorf("%.2f s silent, %d attempts, note %q", s, got.Attempts, got.Result.Note)
	}
}

// A damaged index at the file's end takes no sound, however far the track ends
// before the picture, whether a SeekHead names it or not: every segment is made
// at the first try, as from a whole file.
func TestASoundFileWithADamagedIndexIsWhole(t *testing.T) {
	for _, f := range []struct {
		short   float64
		unnamed bool
	}{{0, false}, {0.6, false}, {3, false}, {0, true}, {3, true}} {
		short := f.short
		path := writeSeekFile(t, t.TempDir(), "f", seekSpec{seconds: soundSeconds, picture: true, padding: 4000, unnamed: f.unnamed,
			audio: []seekTrack{{clip: "sdr.mp4", to: soundSeconds - short}}})
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		cues := int64(bytes.LastIndex(b, []byte{0x1C, 0x53, 0xBB, 0x6B}))
		c := supervised(t, readFault{Path: path, At: cues, Size: int64(len(b))})
		for _, start := range []float64{0, 18, soundSeconds - 6, 18} {
			want := 0.0
			if start == soundSeconds-6 {
				want = short
			}
			got := sound(t, c, path, start)
			if s := silent(t, got); math.Abs(s-want) > 0.1 || got.Attempts != 1 || got.Result.Note != "" {
				t.Errorf("sound %v s short, index unnamed %v, segment at %v s: %.2f s silent, %d attempts, note %q",
					short, f.unnamed, start, s, got.Attempts, got.Result.Note)
			}
		}
	}
}

// Where the index names places far apart, the silence can reach beyond the
// spot, and the note says so.
func TestASoundSpotBetweenFarIndexEntriesIsSaid(t *testing.T) {
	path := writeSeekFile(t, t.TempDir(), "f", seekSpec{seconds: soundSeconds,
		audio: []seekTrack{{clip: "sdr.mp4", listed: true}}})
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	c := supervised(t, readFault{Path: path, At: st.Size() * 18 / soundSeconds, Size: 4 << 10})
	got := sound(t, c, path, 18)
	if s := silent(t, got); s == 0 || !strings.Contains(got.Result.Note, "can be seconds later") {
		t.Errorf("%.2f s silent, note %q", s, got.Result.Note)
	}
	for _, start := range []float64{6, 30} {
		if s := silent(t, sound(t, c, path, start)); s != 0 {
			t.Errorf("segment at %v s: %.2f s silent", start, s)
		}
	}
}

// A hedge does not take a sound job's last try, which alone may answer silence;
// with one try there is none that may.
func TestASoundSpotIsSilenceWithHedging(t *testing.T) {
	path, at := soundFile(t, 0, 21)
	fault := readFault{Path: path, At: at, Size: 4 << 10}
	c := supervised(t, fault, func(c *supervisor.Config) { c.CPUSlots, c.Attempts, c.HedgeAfter = 2, 2, time.Nanosecond })
	if got := sound(t, c, path, 18); got.Result.Note == "" {
		t.Errorf("no note after %d attempts", got.Attempts)
	}
	c = supervised(t, fault, func(c *supervisor.Config) { c.Attempts = 1 })
	if _, err := trySound(c, path, 18); client.ClassOf(err) != api.ClassInternal {
		t.Errorf("one attempt: %v", err)
	}
}
