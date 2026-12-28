package worker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/asticode/go-astiav"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/internal/mkvsub"
	"github.com/zaentrum/live-worker/internal/paths"
	"github.com/zaentrum/live-worker/internal/subtitle"
)

// subtitleLookback is how far before the requested start reading begins: a
// cue that began before it and still shows is kept (from zero).
const subtitleLookback = 30.0

// How a subtitle document's cues were read (api.Result.Path).
const (
	readByIndex = "index" // the blocks a Matroska file's index names
	readByDemux = "demux" // the file, read through
	readKept    = "kept"  // from the last file read through
)

// indexReads is how many blocks of a file are read at once by its index.
const indexReads = 8

// runSubtitle reads the text subtitle stream req.Stream of a file and returns
// it as WebVTT from req.StartSec on, and how it was read. Where a Matroska
// file's index proves that it names every block of the track (internal/mkvsub)
// only those are read; else the stream's packets are demuxed, which reads the
// whole file (the other streams are read and dropped), so the other text
// subtitle tracks are kept from the same read. Each packet's text is turned
// into a cue in Go: there is nothing to decode or encode. Both ways give the
// same document.
func (w *worker) runSubtitle(ctx context.Context, j *jobState, req api.SubtitleRequest) ([]byte, int, string, error) {
	j.setPhase("open")
	in, err := w.openURL(j, "file:"+req.Source.Path, true)
	if err != nil {
		return nil, 0, "", err
	}
	defer func() {
		j.unwatch(in.ii)
		in.close()
	}()
	if st := in.fc.StartTime(); st != astiav.NoPtsValue {
		in.origin = float64(st) / 1e6
	}
	if err := in.pick(astiav.MediaTypeSubtitle, req.Stream); err != nil {
		return nil, 0, "", err
	}
	codec := in.stream.CodecParameters().CodecID().Name()
	if !subtitle.Supported(codec) {
		return nil, 0, "", openErr("subtitle stream %d is %s: not text (bitmap subtitles have no WebVTT form)", req.Stream, codec)
	}
	from := req.StartSec - subtitleLookback
	answer := func(cues []subtitle.Cue, how string) ([]byte, int, string, error) {
		return subtitle.WebVTT(cues, req.StartSec), len(cues), how, nil
	}
	// What is opened here beside the libraries is the file the path check
	// resolves the source to; "" (gone meanwhile) leaves the source to them.
	path, err := w.roots.Check(ctx, req.Source.Path)
	if errors.Is(err, paths.ErrAway) || errors.Is(err, paths.ErrBusy) {
		return nil, 0, "", err
	}
	if err != nil {
		path = ""
	}
	// A read from the start of the file is the same for every such request.
	file, matroska := fileIdentity(path), strings.Contains(in.fc.InputFormat().Name(), "matroska")
	if from <= 0 && matroska {
		if cues, ok := w.texts.get(file, req.Stream); ok {
			return answer(cues, readKept)
		}
	}
	if matroska && !w.noIndex {
		j.setPhase("index")
		cues, err := w.cuesByIndex(ctx, j, in, path, req.Stream, codec, from)
		switch {
		case err == nil:
			return answer(cues, readByIndex)
		case !errors.Is(err, mkvsub.ErrUnproven):
			return nil, 0, "", err
		}
		log.Printf("job %s: reading the whole file: %v", j.id, err)
	}
	if from > 0 {
		in.seekSubtitles(from)
	}
	j.setPhase("demux")
	if matroska {
		in.everyPacket()
	}
	// The other text subtitle tracks come through the same read.
	others := map[int]*otherTrack{}
	if from <= 0 && matroska {
		n := 0
		for _, s := range in.fc.Streams() {
			if s.CodecParameters().MediaType() != astiav.MediaTypeSubtitle {
				continue
			}
			if c := s.CodecParameters().CodecID().Name(); n != req.Stream && subtitle.Supported(c) {
				others[s.Index()] = &otherTrack{n: n, codec: c, tb: s.TimeBase()}
			}
			n++
		}
	}
	tb := in.stream.TimeBase()
	pkt := astiav.AllocPacket()
	defer pkt.Free()
	var cues []subtitle.Cue
	whole, kept := false, 0
	for {
		if err := j.check(ctx); err != nil {
			return nil, 0, "", err
		}
		if err := in.fc.ReadFrame(pkt); err != nil {
			// A file that ends early is at its end; a read that failed is no
			// document.
			if err := readFailure(j, err); err != nil {
				return nil, 0, "", err
			}
			whole = true
			break
		}
		j.progress()
		if o := others[pkt.StreamIndex()]; o != nil {
			if c, ok := cueOfPacket(o.codec, o.tb, in.origin, pkt); ok && kept <= maxKeptText {
				kept += len(c.Text) + 64
				o.cues = append(o.cues, c)
			}
			pkt.Unref()
			continue
		}
		if pkt.StreamIndex() != in.stream.Index() {
			pkt.Unref()
			continue
		}
		j.packets.Add(1)
		c, ok := cueOfPacket(codec, tb, in.origin, pkt)
		pkt.Unref()
		if !ok {
			continue
		}
		cues = append(cues, c)
		kept += len(c.Text) + 64
		j.encoded.Add(1)
	}
	if whole && from <= 0 && matroska && kept <= maxKeptText {
		tracks := map[int][]subtitle.Cue{req.Stream: cues}
		for _, o := range others {
			tracks[o.n] = o.cues
		}
		w.texts.put(file, tracks)
	}
	return answer(cues, readByDemux)
}

// seekSubtitles positions a subtitle read at from (seconds from the source's
// start). Best effort: a container that cannot seek is read from the start.
func (in *input) seekSubtitles(from float64) {
	_ = in.fc.SeekFrame(-1, int64((from+in.origin)*1e6), astiav.NewSeekFlags(astiav.SeekFlagBackward))
}

// everyPacket makes the reads that follow return the packets of every stream,
// not only those of the one picked: a Matroska file's other blocks are read
// either way, and each one returned is progress, over a long stretch without a
// line too. It comes after a seek, which goes by the picked stream alone.
func (in *input) everyPacket() {
	for _, s := range in.fc.Streams() {
		s.SetDiscard(astiav.DiscardDefault)
	}
}

// readFailure is what a read of the job's input that ended with err failed of:
// nil at the end of the file, where a file that ends early is too.
func readFailure(j *jobState, err error) error {
	switch r := j.abortReason(); {
	case r != "":
		return errAborted{r}
	case errors.Is(err, astiav.ErrEof):
		return nil
	}
	return srcErr("read: %v", err)
}

// cueOf is the cue of one event of a subtitle stream of codec: its time and
// duration in tb units and its payload. ok false for a malformed event: the
// others still show.
func cueOf(codec string, tb astiav.Rational, origin float64, pts, duration int64, data []byte) (subtitle.Cue, bool) {
	start := float64(pts)*tb.Float64() - origin
	end := start
	if duration > 0 {
		end = start + float64(duration)*tb.Float64()
	}
	text, err := subtitle.Text(codec, data)
	if err != nil {
		return subtitle.Cue{}, false
	}
	return subtitle.Cue{Start: start, End: end, Text: text}, true
}

func cueOfPacket(codec string, tb astiav.Rational, origin float64, pkt *astiav.Packet) (subtitle.Cue, bool) {
	pts := pkt.Pts()
	if pts == astiav.NoPtsValue {
		pts = pkt.Dts()
	}
	if pts == astiav.NoPtsValue {
		return subtitle.Cue{}, false
	}
	return cueOf(codec, tb, origin, pts, pkt.Duration(), pkt.Data())
}

// cuesByIndex are the cues a read of the file at path from from on (seconds,
// from the start when not positive) would give for its subtitle stream stream,
// read by the file's index; an error that wraps mkvsub.ErrUnproven when the
// file has to be read for them.
func (w *worker) cuesByIndex(ctx context.Context, j *jobState, in *input, path string, stream int, codec string, from float64) ([]subtitle.Cue, error) {
	unproven := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", mkvsub.ErrUnproven, fmt.Sprintf(format, a...))
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, unproven("%v", err)
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return nil, unproven("%v", err)
	}
	f, err := mkvsub.Open(file, st.Size(), mkvsub.Options{
		Check:    func() error { return j.check(ctx) },
		Progress: j.progress,
		Parallel: indexReads,
	})
	if err != nil {
		return nil, err
	}
	tracks, err := f.Subtitles()
	if err != nil {
		return nil, err
	}
	// The stream the libraries picked must be the track read here.
	streams := 0
	for _, s := range in.fc.Streams() {
		if s.CodecParameters().MediaType() == astiav.MediaTypeSubtitle {
			streams++
		}
	}
	tb := in.stream.TimeBase()
	switch {
	case streams != len(tracks) || stream >= len(tracks) || tracks[stream].Codec != codec:
		return nil, unproven("its tracks are not the streams")
	case math.Abs(tb.Float64()-float64(f.Scale())/1e9) > 1e-15:
		return nil, unproven("its timestamp scale is not the stream's")
	}
	blocks, err := f.Blocks(stream)
	if err != nil {
		return nil, err
	}
	for _, b := range blocks {
		// The libraries say when a block shows that lasts but has no time of
		// its own (it lies before the start of time): after the one before it.
		if !b.HasPTS && b.Duration > 0 {
			return nil, unproven("a block before the start of time")
		}
	}
	if from > 0 && len(blocks) > 0 {
		if blocks, err = w.fromSeek(ctx, j, in, blocks, from); err != nil {
			return nil, err
		}
	}
	cues := make([]subtitle.Cue, 0, len(blocks))
	for _, b := range blocks {
		// The libraries give no packet for an empty frame, so it does not end
		// the cue before it either.
		if !b.HasPTS || len(b.Data) == 0 {
			continue
		}
		if c, ok := cueOf(codec, tb, in.origin, b.PTS, b.Duration, b.Data); ok {
			cues = append(cues, c)
		}
	}
	j.packets.Add(int64(len(blocks)))
	j.encoded.Add(int64(len(cues)))
	return cues, nil
}

// fromSeek are the blocks a read that seeks to from would come through. Where
// that seek lands is the libraries' to say: it is made, and the first packet
// after it tells. It is one Cluster's read.
func (w *worker) fromSeek(ctx context.Context, j *jobState, in *input, blocks []mkvsub.Block, from float64) ([]mkvsub.Block, error) {
	// At or past the last block the libraries read on to the end of the file
	// for a later one, and then start at the last one's Cluster.
	last := blocks[0]
	for _, b := range blocks {
		if b.HasPTS && b.PTS >= last.PTS {
			last = b
		}
	}
	tb := in.stream.TimeBase()
	target := math.Round(float64(int64((from+in.origin)*1e6)) / 1e6 / tb.Float64())
	if last.HasPTS && target >= float64(last.PTS) {
		for i, b := range blocks {
			if b.Cluster == last.Cluster {
				return blocks[i:], nil
			}
		}
	}
	in.seekSubtitles(from)
	in.everyPacket()
	pkt := astiav.AllocPacket()
	defer pkt.Free()
	for {
		if err := j.check(ctx); err != nil {
			return nil, err
		}
		if err := in.fc.ReadFrame(pkt); err != nil {
			return nil, readFailure(j, err)
		}
		j.progress()
		pos, ours := pkt.Pos(), pkt.StreamIndex() == in.stream.Index()
		pkt.Unref()
		if !ours || pos < 0 {
			continue
		}
		// pos lies in the first block the read comes to.
		for i, b := range blocks {
			if b.End > pos {
				return blocks[i:], nil
			}
		}
		return nil, nil
	}
}

// otherTrack is a text subtitle track collected beside the one asked for.
type otherTrack struct {
	n     int
	codec string
	tb    astiav.Rational
	cues  []subtitle.Cue
}

// maxKeptText bounds the cues kept from one read of a file.
const maxKeptText = 16 << 20

// keptTexts are the cues of every text subtitle track of the last file this
// process read through: a player asks for the other tracks next, and each
// would read the file again.
type keptTexts struct {
	mu     sync.Mutex
	file   string
	tracks map[int][]subtitle.Cue
}

// fileIdentity names a file as it is now; "" when it cannot be looked at.
func fileIdentity(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s|%d|%d", path, st.Size(), st.ModTime().UnixNano())
}

func (k *keptTexts) get(file string, stream int) ([]subtitle.Cue, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if file == "" || file != k.file {
		return nil, false
	}
	cues, ok := k.tracks[stream]
	return cues, ok
}

func (k *keptTexts) put(file string, tracks map[int][]subtitle.Cue) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.file, k.tracks = file, tracks
}

// subtitleDeadline is a subtitle job's default deadline: a file whose index
// does not serve is read through, which takes as long as reading the file.
const subtitleDeadline = 120 * time.Second

func subtitleJobInfo(j *jobState, req api.SubtitleRequest) {
	j.source, j.track, j.start = req.Source.Path, fmt.Sprintf("subtitle:%d", req.Stream), req.StartSec
}
