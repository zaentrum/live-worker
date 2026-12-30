// Package mkvsub reads one text subtitle track of a Matroska file by the
// file's index: the header, the tracks, the index (Cues) and the statistics
// tags in a few reads, then each indexed block of the track with a small read,
// instead of the whole file.
//
// An index says where blocks are, never that it names all of them. This
// package gives a track's blocks only when the file itself proves that it
// does: the statistics its muxer wrote for the track count its blocks and
// their bytes, and the index leads to exactly that many distinct blocks of the
// track with that many bytes. Anything short of that - no index, a part of
// one, no statistics, statistics another program wrote or older ones, an
// entry that leads elsewhere, a damaged or truncated element - is ErrUnproven,
// and the caller reads the whole file.
//
// The bytes are untrusted: every length and position is bounded before it is
// used, and no loop runs further than the file or a fixed count lets it.
package mkvsub

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// ErrUnproven wraps every reason a track cannot be read by the index.
var ErrUnproven = errors.New("mkvsub: not by index")

func unproven(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrUnproven, fmt.Sprintf(format, a...))
}

// Bounds. A file past one of them is read whole instead.
const (
	headRead       = 64 << 10 // Open's first read
	maxSmall       = 1 << 20  // a SeekHead or an Info
	maxTracks      = 16 << 20
	maxCues        = 32 << 20
	maxTags        = 16 << 20
	maxTopLevel    = 1000    // elements walked before the first Cluster
	maxWalk        = 100_000 // top-level elements walked to an unnamed index
	maxSeeks       = 64      // positions of the SeekHeads followed
	maxTrackCount  = 512     // TrackEntry elements: an empty one is two bytes
	maxEncodings   = 8       // content encodings of one track
	maxSubtitles   = 200_000 // indexed blocks of one track
	maxBlock       = 1 << 20 // one subtitle block, as stored and inflated
	maxData        = 64 << 20
	blockRead      = 4 << 10 // a read at a Cluster or a block
	maxClusterHead = 16      // children of a Cluster before its Timestamp
)

// Track types.
const (
	typeSubtitle = 17
	typeMetadata = 33
)

// Options are how a File reads.
type Options struct {
	// Check is called before every read; its error ends the read and is
	// returned as it is. It may be called from several goroutines.
	Check func() error
	// Progress is called after every read, from several goroutines too.
	Progress func()
	// Parallel is how many blocks are read at once (0: 1).
	Parallel int
}

// File is what Open reads of a Matroska file.
type File struct {
	r    io.ReaderAt
	size int64
	o    Options

	segment, segmentEnd int64
	// scale is how many nanoseconds a timestamp unit lasts.
	scale      int64
	writingApp string
	date       string // DateUTC as the statistics tags write it; "" without one
	tracks     []track
	cues       []byte
	stats      map[uint64]*trackStats // by TrackUID
}

type track struct {
	number, uid     uint64
	kind            uint64
	codecID         string
	defaultDuration uint64
	codecDelay      uint64
	timeScale       float64
	encodings       []encoding
}

type encoding struct {
	scope, kind, algo uint64
	settings          []byte
}

// trackStats are a track's statistics tags; twice with two values, they are
// none.
type trackStats struct {
	frames, bytes, app, date string
	conflict                 bool
}

// Track is a subtitle track of a file.
type Track struct {
	// Codec is the codec as libavformat names it ("subrip", "ass", "text"),
	// "" for one this package does not read.
	Codec string
}

// Open reads the header, the tracks, the index and the tags of the Matroska
// file r of size bytes.
func Open(r io.ReaderAt, size int64, o Options) (*File, error) {
	f := &File{r: r, size: size, o: o, scale: 1_000_000, stats: map[uint64]*trackStats{}}
	if err := f.open(); err != nil {
		return nil, err
	}
	return f, f.walk()
}

// open reads the EBML header and finds the Segment.
func (f *File) open() error {
	size := f.size
	head, err := f.readAt(0, min(int64(headRead), size))
	if err != nil {
		return err
	}
	h, ok := readHeader(head)
	if !ok || h.id != idEBML || h.size < 0 || h.size > int64(len(head)-h.hlen) {
		return unproven("no EBML header")
	}
	docType := ""
	if err := children(head[h.hlen:h.hlen+int(h.size)], func(id uint32, data []byte) error {
		if id == idDocType {
			docType = stringOf(data)
		}
		return nil
	}); err != nil {
		return err
	}
	if docType != "matroska" && docType != "webm" {
		return unproven("doctype %q", docType)
	}
	pos := int64(h.hlen) + h.size
	seg, ok := readHeader(head[pos:])
	if !ok || seg.id != idSegment {
		return unproven("no Segment")
	}
	f.segment = pos + int64(seg.hlen)
	f.segmentEnd = size
	if seg.size >= 0 && seg.size < size-f.segment {
		f.segmentEnd = f.segment + seg.size
	}
	return nil
}

// readAt is the n bytes at pos, fewer at the end of the file.
func (f *File) readAt(pos, n int64) ([]byte, error) {
	if pos < 0 || pos >= f.size || n <= 0 {
		return nil, unproven("a read at %d of a file of %d bytes", pos, f.size)
	}
	if f.o.Check != nil {
		if err := f.o.Check(); err != nil {
			return nil, err
		}
	}
	b := make([]byte, min(n, f.size-pos))
	got, err := f.r.ReadAt(b, pos)
	if f.o.Progress != nil {
		f.o.Progress()
	}
	if got < len(b) {
		return nil, unproven("read at %d: %v", pos, err)
	}
	return b, nil
}

// header is the header of the element at pos.
func (f *File) header(pos int64) (header, error) {
	b, err := f.readAt(pos, 16)
	if err != nil {
		return header{}, err
	}
	h, ok := readHeader(b)
	if !ok {
		return header{}, unproven("no element at %d", pos)
	}
	return h, nil
}

// payload is the payload of the element h at pos, at most limit bytes.
func (f *File) payload(pos int64, h header, limit int64) ([]byte, error) {
	start := pos + int64(h.hlen)
	if h.size < 0 || h.size > limit || h.size > f.size-start {
		return nil, unproven("element 0x%x at %d of %d bytes", h.id, pos, h.size)
	}
	if h.size == 0 {
		return nil, nil
	}
	return f.readAt(start, h.size)
}

// walk reads the Segment's elements up to the first Cluster, then those the
// SeekHeads point to.
func (f *File) walk() error {
	seen := map[int64]bool{}
	var seeks []int64
	element := func(pos int64, h header) error {
		if seen[pos] {
			return nil
		}
		seen[pos] = true
		var limit int64
		switch h.id {
		case idSeekHead, idInfo:
			limit = maxSmall
		case idTracks:
			limit = maxTracks
		case idCues:
			limit = maxCues
		case idTags:
			limit = maxTags
		default:
			return nil
		}
		b, err := f.payload(pos, h, limit)
		if err != nil {
			return err
		}
		switch h.id {
		case idSeekHead:
			return f.seekHead(b, func(_ uint32, at int64) {
				if len(seeks) < maxSeeks {
					seeks = append(seeks, at)
				}
			})
		case idInfo:
			return f.info(b)
		case idTracks:
			if f.tracks != nil {
				return nil
			}
			return f.readTracks(b)
		case idCues:
			if f.cues == nil {
				f.cues = b
			}
		case idTags:
			return f.tags(b)
		}
		return nil
	}
	pos := f.segment
	for n := 0; pos < f.segmentEnd && n < maxTopLevel; n++ {
		h, err := f.header(pos)
		if err != nil {
			return err
		}
		if h.id == idCluster || h.size < 0 {
			break
		}
		if err := element(pos, h); err != nil {
			return err
		}
		if h.size > f.segmentEnd {
			break
		}
		pos += int64(h.hlen) + h.size
	}
	for i := 0; i < len(seeks) && i < maxSeeks; i++ {
		at := seeks[i]
		if at < f.segment || at >= f.segmentEnd || seen[at] {
			continue
		}
		h, err := f.header(at)
		if err != nil {
			return err
		}
		if err := element(at, h); err != nil {
			return err
		}
	}
	if len(f.tracks) == 0 {
		return unproven("no Tracks")
	}
	return nil
}

// seekHead hands the positions a SeekHead names for the elements Open reads
// to add.
func (f *File) seekHead(b []byte, add func(id uint32, at int64)) error {
	return children(b, func(id uint32, data []byte) error {
		if id != idSeek {
			return nil
		}
		var target, at uint64
		has := false
		if err := children(data, func(id uint32, data []byte) (err error) {
			switch id {
			case idSeekID:
				target, err = uintOf(data)
			case idSeekPos:
				at, err = uintOf(data)
				has = true
			}
			return err
		}); err != nil {
			return err
		}
		switch target {
		case idSeekHead, idInfo, idTracks, idCues, idTags:
			if has && at < uint64(f.segmentEnd-f.segment) {
				add(uint32(target), f.segment+int64(at))
			}
		}
		return nil
	})
}

// IndexBehindMedia looks for the index (Cues) of the Matroska file r behind
// its media: by its SeekHead, else by walking the headers of the Clusters, as
// far as the byte until and no further. The index itself is not read.
//
// whole: the answer is the file's: the index starts at index, or (0) there is
// none behind the media. Else next, when set, is where the walk passed until:
// no index starts before it, and a later search goes on from there (from; 0:
// from the start). Neither: the search failed, which says nothing.
func IndexBehindMedia(r io.ReaderAt, size, from, until int64, o Options) (index, next int64, whole bool) {
	f := &File{r: r, size: size, o: o}
	if f.open() != nil {
		return 0, 0, false
	}
	cues, media, pos := int64(0), from > 0, f.segment
	if media {
		pos = from
	}
	for n := 0; pos < f.segmentEnd; n++ {
		if media && pos > until {
			return 0, pos, false
		}
		if n >= maxWalk || !media && n >= maxTopLevel {
			return 0, 0, false
		}
		h, err := f.header(pos)
		if err != nil {
			return 0, 0, false
		}
		if !media && h.id == idCluster {
			if cues > pos {
				return cues, 0, true
			}
			if cues != 0 { // in front of the media
				return 0, 0, true
			}
			media = true
		}
		if media && h.id == idCues {
			return pos, 0, true
		}
		if h.size < 0 || h.size > f.segmentEnd {
			return 0, 0, false
		}
		if !media && h.id == idSeekHead {
			b, err := f.payload(pos, h, maxSmall)
			if err != nil || f.seekHead(b, func(id uint32, at int64) {
				if id == idCues {
					cues = at
				}
			}) != nil {
				return 0, 0, false
			}
		}
		pos += int64(h.hlen) + h.size
	}
	return 0, 0, true
}

// epoch is what DateUTC counts its nanoseconds from.
var epoch = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)

func (f *File) info(b []byte) error {
	return children(b, func(id uint32, data []byte) error {
		switch id {
		case idTSScale:
			v, err := uintOf(data)
			if err != nil || v > 1<<31 {
				return unproven("a timestamp scale of %d", v)
			}
			if v > 0 {
				f.scale = int64(v)
			}
		case idWriting:
			f.writingApp = stringOf(data)
		case idDateUTC:
			if v, err := uintOf(data); err == nil && len(data) == 8 {
				f.date = epoch.Add(time.Duration(int64(v))).Format("2006-01-02 15:04:05")
			}
		}
		return nil
	})
}

func (f *File) readTracks(b []byte) error {
	f.tracks = []track{}
	return children(b, func(id uint32, data []byte) error {
		if id != idTrackEntry {
			return nil
		}
		if len(f.tracks) == maxTrackCount {
			return unproven("more than %d tracks", maxTrackCount)
		}
		t := track{timeScale: 1}
		if err := children(data, func(id uint32, data []byte) (err error) {
			switch id {
			case idTrackNumber:
				t.number, err = uintOf(data)
			case idTrackUID:
				t.uid, err = uintOf(data)
			case idTrackType:
				t.kind, err = uintOf(data)
			case idCodecID:
				t.codecID = stringOf(data)
			case idDefaultDuration:
				t.defaultDuration, err = uintOf(data)
			case idCodecDelay:
				t.codecDelay, err = uintOf(data)
			case idTrackTSScale:
				t.timeScale, err = floatOf(data)
			case idContentEncs:
				err = children(data, func(id uint32, data []byte) error {
					if id != idContentEnc {
						return nil
					}
					if len(t.encodings) == maxEncodings {
						return unproven("more than %d content encodings", maxEncodings)
					}
					e, err := readEncoding(data)
					t.encodings = append(t.encodings, e)
					return err
				})
			}
			return err
		}); err != nil {
			return err
		}
		f.tracks = append(f.tracks, t)
		return nil
	})
}

func readEncoding(b []byte) (encoding, error) {
	e := encoding{scope: 1}
	err := children(b, func(id uint32, data []byte) (err error) {
		switch id {
		case idContentEncScope:
			e.scope, err = uintOf(data)
		case idContentEncType:
			e.kind, err = uintOf(data)
		case idContentEncrypt:
			e.kind = 1
		case idContentComp:
			err = children(data, func(id uint32, data []byte) (err error) {
				switch id {
				case idContentCompAlgo:
					e.algo, err = uintOf(data)
				case idContentCompSet:
					e.settings = data
				}
				return err
			})
		}
		return err
	})
	return e, err
}

func (f *File) tags(b []byte) error {
	return children(b, func(id uint32, data []byte) error {
		if id != idTag {
			return nil
		}
		var uids []uint64
		values := map[string]string{}
		if err := children(data, func(id uint32, data []byte) error {
			switch id {
			case idTargets:
				return children(data, func(id uint32, data []byte) error {
					if id != idTagTrackUID {
						return nil
					}
					v, err := uintOf(data)
					if v != 0 && len(uids) < 64 {
						uids = append(uids, v)
					}
					return err
				})
			case idSimpleTag:
				name, value := "", ""
				if err := children(data, func(id uint32, data []byte) error {
					switch id {
					case idTagName:
						name = stringOf(data)
					case idTagString:
						value = stringOf(data)
					}
					return nil
				}); err != nil {
					return err
				}
				switch name {
				case "NUMBER_OF_FRAMES", "NUMBER_OF_BYTES", "_STATISTICS_WRITING_APP", "_STATISTICS_WRITING_DATE_UTC":
					values[name] = value
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if len(values) == 0 {
			return nil // a tag of something else, a track's duration say
		}
		for _, uid := range uids {
			s := f.stats[uid]
			if s == nil {
				if len(f.stats) >= 4096 {
					return unproven("statistics of too many tracks")
				}
				s = &trackStats{}
				f.stats[uid] = s
			}
			set := func(dst *string, name string) {
				v, ok := values[name]
				switch {
				case !ok:
				case *dst != "" && *dst != v:
					s.conflict = true
				default:
					*dst = v
				}
			}
			set(&s.frames, "NUMBER_OF_FRAMES")
			set(&s.bytes, "NUMBER_OF_BYTES")
			set(&s.app, "_STATISTICS_WRITING_APP")
			set(&s.date, "_STATISTICS_WRITING_DATE_UTC")
		}
		return nil
	})
}

// Scale is how many nanoseconds a timestamp unit of the file lasts.
func (f *File) Scale() int64 { return f.scale }

// subtitles are the file's subtitle tracks in the order libavformat makes its
// subtitle streams in.
func (f *File) subtitles() ([]*track, error) {
	var out []*track
	for i := range f.tracks {
		t := &f.tracks[i]
		switch {
		case t.kind == typeMetadata:
			// libavformat makes some of these subtitle streams and some not.
			return nil, unproven("a metadata track")
		case t.kind == typeSubtitle && (strings.HasPrefix(t.codecID, "S") || strings.HasPrefix(t.codecID, "D")):
			out = append(out, t)
		}
	}
	return out, nil
}

// Subtitles are the file's subtitle tracks, the n-th the file's n-th subtitle
// stream.
func (f *File) Subtitles() ([]Track, error) {
	subs, err := f.subtitles()
	if err != nil {
		return nil, err
	}
	out := make([]Track, len(subs))
	for i, t := range subs {
		out[i] = Track{Codec: codecName(t.codecID)}
	}
	return out, nil
}

func codecName(id string) string {
	switch id {
	case "S_TEXT/UTF8":
		return "subrip"
	case "S_TEXT/ASS", "S_TEXT/SSA", "S_ASS", "S_SSA":
		return "ass"
	case "S_TEXT/ASCII":
		return "text"
	}
	return ""
}

// statsOf are the number of blocks and of bytes of the track's frames, as
// the program that wrote the file counted them when it wrote it.
func (f *File) statsOf(t *track) (frames, size uint64, err error) {
	s := f.stats[t.uid]
	switch {
	case t.uid == 0 || s == nil:
		return 0, 0, unproven("no statistics for the track")
	case s.conflict:
		return 0, 0, unproven("statistics that contradict each other")
	case f.date == "" || s.date != f.date:
		return 0, 0, unproven("statistics of another time than the file")
	case f.writingApp == "" || (s.app != f.writingApp &&
		!(strings.HasPrefix(s.app, "mkvpropedit ") && strings.HasPrefix(f.writingApp, "mkvmerge "))):
		// A program that rewrites a file may copy the tags it found.
		return 0, 0, unproven("statistics another program wrote")
	}
	if frames, err = strconv.ParseUint(s.frames, 10, 63); err != nil {
		return 0, 0, unproven("no number of blocks")
	}
	if size, err = strconv.ParseUint(s.bytes, 10, 63); err != nil {
		return 0, 0, unproven("no number of bytes")
	}
	return frames, size, nil
}
