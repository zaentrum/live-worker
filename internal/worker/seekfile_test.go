package worker

// The Matroska files of the audio seek tests, written from the clips under
// testdata/ looped. FFmpeg's muxer decides the interleaving, never laces and
// always indexes the picture alone; here each of these is chosen.

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/asticode/go-astiav"

	"github.com/zaentrum/live-worker/internal/testpkg"
)

// seekSpec is one file.
type seekSpec struct {
	seconds float64
	picture bool
	// keyEvery marks every n-th of the clip's keyframes (one every 2 s) and
	// lists only those: a longer keyframe distance.
	keyEvery int
	cueEvery int // list only every n-th of the marked keyframes: cues further apart
	padding  int // bytes of filler in each picture frame, to give the file weight
	cover    bool
	noIndex  bool // no Cues
	unnamed  bool // Cues that no SeekHead names
	audio    []seekTrack
}

type seekTrack struct {
	clip string
	lace int // frames in a block (0, 1: not laced)
	// ahead: the track is stored this many seconds before the picture of the
	// same moment (negative: after it).
	ahead    float64
	from, to float64    // where the track has sound (0, 0: all of it)
	gap      [2]float64 // a stretch without sound within that
	listed   bool       // the Cues list the track too
}

type clip struct {
	kind                    astiav.MediaType
	codec                   string
	extra                   []byte
	width, height           int
	rate, channels, samples int
	data                    [][]byte
	pts                     []float64 // picture: in the clip, in seconds
	key                     []bool
	length                  float64
}

func readClip(t *testing.T, name string, kind astiav.MediaType) clip {
	t.Helper()
	td, err := testpkg.Testdata()
	if err != nil {
		t.Fatal(err)
	}
	fc := astiav.AllocFormatContext()
	defer fc.Free()
	if err := fc.OpenInput(filepath.Join(td, name), nil, nil); err != nil {
		t.Fatal(err)
	}
	defer fc.CloseInput()
	if err := fc.FindStreamInfo(nil); err != nil {
		t.Fatal(err)
	}
	var st *astiav.Stream
	for _, s := range fc.Streams() {
		if s.CodecParameters().MediaType() == kind {
			st = s
			break
		}
	}
	if st == nil {
		t.Fatalf("%s has no %s", name, kind)
	}
	cp := st.CodecParameters()
	c := clip{kind: kind, extra: bytes.Clone(cp.ExtraData()), width: cp.Width(), height: cp.Height(),
		rate: cp.SampleRate(), channels: cp.ChannelLayout().Channels(), samples: cp.FrameSize()}
	switch cp.CodecID() {
	case astiav.CodecIDH264:
		c.codec = "V_MPEG4/ISO/AVC"
	case astiav.CodecIDAc3:
		c.codec, c.samples = "A_AC3", 1536
	case astiav.CodecIDAac:
		c.codec, c.samples = "A_AAC", 1024
	default:
		t.Fatalf("%s: codec %s", name, cp.CodecID().Name())
	}
	pkt := astiav.AllocPacket()
	defer pkt.Free()
	for fc.ReadFrame(pkt) == nil {
		if pkt.StreamIndex() == st.Index() {
			c.data = append(c.data, bytes.Clone(pkt.Data()))
			c.pts = append(c.pts, float64(pkt.Pts())*st.TimeBase().Float64())
			c.key = append(c.key, pkt.Flags().Has(astiav.PacketFlagKey))
		}
		pkt.Unref()
	}
	c.length = float64(len(c.data)) * 1001 / 24000
	return c
}

// el is one EBML element; its size is always written in eight bytes.
func el(id uint32, payload ...[]byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, id)
	for b[0] == 0 {
		b = b[1:]
	}
	body := slices.Concat(payload...)
	b = binary.BigEndian.AppendUint64(b, 1<<56|uint64(len(body)))
	return append(b, body...)
}

func elUint(id uint32, v uint64) []byte { return el(id, binary.BigEndian.AppendUint64(nil, v)) }
func elStr(id uint32, v string) []byte  { return el(id, []byte(v)) }
func elFloat(id uint32, v float64) []byte {
	return el(id, binary.BigEndian.AppendUint64(nil, math.Float64bits(v)))
}

// block is one SimpleBlock to be.
type block struct {
	order  float64 // where it stands in the file
	ms     int64
	track  int
	key    bool
	cue    bool // the Cues list it
	opens  bool // it starts a cluster
	frames [][]byte
}

func (b block) bytes(clusterMS int64) []byte {
	d := []byte{0x80 | byte(b.track)}
	d = binary.BigEndian.AppendUint16(d, uint16(int16(b.ms-clusterMS)))
	var flags byte
	if b.key {
		flags = 0x80
	}
	if len(b.frames) > 1 { // Xiph lacing
		d = append(d, flags|0x02, byte(len(b.frames)-1))
		for _, f := range b.frames[:len(b.frames)-1] {
			n := len(f)
			for ; n >= 255; n -= 255 {
				d = append(d, 255)
			}
			d = append(d, byte(n))
		}
	} else {
		d = append(d, flags)
	}
	return el(0xA3, append([][]byte{d}, b.frames...)...)
}

// writeSeekFile writes the file into dir.
func writeSeekFile(t *testing.T, dir, name string, s seekSpec) string {
	t.Helper()
	var tracks []byte
	var blocks []block
	end := 0.0
	number := 0
	if s.picture {
		c := readClip(t, "sdr.mp4", astiav.MediaTypeVideo)
		number++
		tracks = append(tracks, el(0xAE, elUint(0xD7, 1), elUint(0x73C5, 1), elUint(0x83, 1), elStr(0x86, c.codec),
			el(0x63A2, c.extra), el(0xE0, elUint(0xB0, uint64(c.width)), elUint(0xBA, uint64(c.height))))...)
		const frame = 1001.0 / 24000
		keys, marked := 0, 0
		for i := 0; float64(i)*frame < s.seconds; i++ {
			k := i % len(c.data)
			pts := float64(i/len(c.data))*c.length + c.pts[k]
			data := c.data[k]
			if s.padding > 0 { // a filler data NAL, which a decoder passes over
				fill := append([]byte{0x0C}, bytes.Repeat([]byte{0xFF}, s.padding)...)
				fill = append(fill, 0x80)
				data = slices.Concat(data, binary.BigEndian.AppendUint32(nil, uint32(len(fill))), fill)
			}
			key, cue := false, false
			if c.key[k] {
				key = keys%max(1, s.keyEvery) == 0
				keys++
			}
			if key {
				cue = marked%max(1, s.cueEvery) == 0
				marked++
			}
			blocks = append(blocks, block{order: float64(i) * frame, ms: int64(math.Round(pts * 1000)), track: 1,
				key: key, cue: cue, opens: key, frames: [][]byte{data}})
			end = math.Max(end, pts+frame)
		}
	}
	for _, tr := range s.audio {
		c := readClip(t, tr.clip, astiav.MediaTypeAudio)
		number++
		entry := [][]byte{elUint(0xD7, uint64(number)), elUint(0x73C5, uint64(number)), elUint(0x83, 2), elStr(0x86, c.codec),
			elUint(0x23E383, uint64(math.Round(float64(c.samples)/float64(c.rate)*1e9))),
			el(0xE1, elFloat(0xB5, float64(c.rate)), elUint(0x9F, uint64(c.channels)))}
		if len(c.extra) > 0 {
			entry = append(entry, el(0x63A2, c.extra))
		}
		tracks = append(tracks, el(0xAE, entry...)...)
		to := tr.to
		if to == 0 {
			to = s.seconds
		}
		at := func(i int) float64 { return float64(i) * float64(c.samples) / float64(c.rate) }
		listedAt := -10.0
		for i := 0; at(i) < to; {
			if at(i) < tr.from || (at(i) >= tr.gap[0] && at(i) < tr.gap[1]) {
				i++
				continue
			}
			b := block{order: at(i) - tr.ahead, ms: int64(math.Round(at(i) * 1000)), track: number, key: true}
			if tr.listed && at(i)-listedAt >= 5 {
				b.cue, listedAt = true, at(i)
			}
			for n := 0; n < max(1, tr.lace) && at(i) < to; n, i = n+1, i+1 {
				b.frames = append(b.frames, c.data[i%len(c.data)])
			}
			blocks = append(blocks, b)
			end = math.Max(end, at(i))
		}
	}
	slices.SortStableFunc(blocks, func(a, b block) int {
		switch {
		case a.order < b.order:
			return -1
		case a.order > b.order:
			return 1
		}
		return a.track - b.track
	})

	info := el(0x1549A966, elUint(0x2AD7B1, 1000000), elFloat(0x4489, end*1000), elStr(0x4D80, "test"), elStr(0x5741, "test"))
	head := slices.Concat(info, el(0x1654AE6B, tracks))
	if s.cover {
		var img bytes.Buffer
		if err := png.Encode(&img, image.NewGray(image.Rect(0, 0, 8, 8))); err != nil {
			t.Fatal(err)
		}
		head = append(head, el(0x1941A469, el(0x61A7, elStr(0x466E, "cover.png"), elStr(0x4660, "image/png"),
			el(0x465C, img.Bytes()), elUint(0x46AE, 9)))...)
	}
	seekHead := func(cues uint64) []byte {
		return el(0x114D9B74, el(0x4DBB, el(0x53AB, []byte{0x1C, 0x53, 0xBB, 0x6B}), elUint(0x53AC, cues)))
	}
	before := len(head)
	if !s.noIndex && !s.unnamed {
		before += len(seekHead(0))
	}

	// The clusters: a new one at a listed keyframe, after 2 s of file, or
	// when a block's time no longer fits into the cluster's.
	var clusters []byte
	type cue struct {
		ms    int64
		track int
		pos   uint64
	}
	var cues []cue
	for i := 0; i < len(blocks); {
		first := blocks[i]
		pos := uint64(before + len(clusters))
		body := [][]byte{elUint(0xE7, uint64(first.ms))}
		for ; i < len(blocks); i++ {
			b := blocks[i]
			if b.ms != first.ms && len(body) > 1 &&
				(b.opens || b.order-first.order >= 2 || b.ms-first.ms > 30000 || first.ms-b.ms > 30000) {
				break
			}
			body = append(body, b.bytes(first.ms))
			if b.cue {
				cues = append(cues, cue{b.ms, b.track, pos})
			}
		}
		clusters = append(clusters, el(0x1F43B675, body...)...)
	}
	segment := slices.Concat(head, clusters)
	if !s.noIndex {
		slices.SortStableFunc(cues, func(a, b cue) int { return int(a.ms - b.ms) })
		var points []byte
		for _, c := range cues {
			points = append(points, el(0xBB, elUint(0xB3, uint64(c.ms)),
				el(0xB7, elUint(0xF7, uint64(c.track)), elUint(0xF1, c.pos)))...)
		}
		segment = slices.Concat(segment, el(0x1C53BB6B, points))
		if !s.unnamed {
			segment = slices.Concat(seekHead(uint64(before+len(clusters))), segment)
		}
	}
	file := slices.Concat(el(0x1A45DFA3, elUint(0x4286, 1), elUint(0x42F7, 1), elUint(0x42F2, 4), elUint(0x42F3, 8),
		elStr(0x4282, "matroska"), elUint(0x4287, 4), elUint(0x4285, 2)), el(0x18538067, segment))
	path := filepath.Join(dir, name+".mkv")
	if err := os.WriteFile(path, file, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
