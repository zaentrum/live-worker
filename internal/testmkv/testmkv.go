// Package testmkv writes small Matroska files for tests: a track of silence
// (PCM, which the libraries open from its header alone) and text subtitle
// tracks, with the index and the statistics a muxer writes - or parts of
// them, or wrong ones, as a test asks. It is not used by the service.
package testmkv

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
)

// Track is a subtitle track.
type Track struct {
	Codec string // "S_TEXT/UTF8", "S_TEXT/ASS", …
	Zlib  bool   // its blocks are compressed
	Strip []byte // bytes stripped off the front of every block
}

// Event is one subtitle block of the n-th subtitle track, at At ms for
// Duration ms (0: a SimpleBlock, which has none).
type Event struct {
	Track    int
	At       int64
	Duration int64
	Text     string
}

// Entry is an index entry of an Event, as Spec.Index may change it.
type Entry struct {
	Time, Track, Cluster, Relative uint64
}

// Spec is a file to write.
type Spec struct {
	Tracks    []Track
	Events    []Event
	Seconds   int // of silence
	ClusterMs int // 0: 5000
	Rate      int // of the silence in samples a second (16 bit, mono); 0: 8000

	NoIndex bool // no Cues at all
	// Index says what the index has of the i-th Event: false leaves it out,
	// and it may change the entry.
	Index func(i int, e *Entry) bool

	NoStats bool
	App     string // the writing application; "": "mkvmerge v1.0"
	// StatsApp and StatsDate are what the statistics say wrote them and
	// when; "": the file's own.
	StatsApp, StatsDate string
	// Frames changes the number of blocks the statistics give a track.
	Frames func(track, n int) int
}

// Layout is where the parts of a written file are.
type Layout struct {
	// Blocks are the offsets of the Events' block elements, in Events' order,
	// Clusters those of their Clusters.
	Blocks, Clusters []int64
	// FirstCluster and Cues are the offsets of those elements.
	FirstCluster, Cues int64
}

// Date is when the files say they were written.
var Date = time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)

func id(v uint32) []byte {
	b := binary.BigEndian.AppendUint32(nil, v)
	for b[0] == 0 {
		b = b[1:]
	}
	return b
}

// El is an element of id with the payload, its size in eight bytes so that
// positions do not depend on values.
func El(v uint32, payload ...[]byte) []byte {
	p := bytes.Join(payload, nil)
	b := id(v)
	b = binary.BigEndian.AppendUint64(b, uint64(len(p))|1<<56)
	return append(b, p...)
}

// Uint is an unsigned integer element.
func Uint(v uint32, n uint64) []byte { return El(v, binary.BigEndian.AppendUint64(nil, n)) }

func str(v uint32, s string) []byte { return El(v, []byte(s)) }

func float(v uint32, f float64) []byte {
	return El(v, binary.BigEndian.AppendUint64(nil, math.Float64bits(f)))
}

// Write is the file of s.
func Write(s Spec) ([]byte, Layout) {
	if s.ClusterMs == 0 {
		s.ClusterMs = 5000
	}
	if s.Rate == 0 {
		s.Rate = 8000
	}
	if s.App == "" {
		s.App = "mkvmerge v1.0"
	}
	if s.StatsApp == "" {
		s.StatsApp = s.App
	}
	if s.StatsDate == "" {
		s.StatsDate = Date.Format("2006-01-02 15:04:05")
	}
	ns := Date.Sub(time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC))
	info := El(0x1549A966, Uint(0x2AD7B1, 1_000_000), float(0x4489, float64(s.Seconds*1000)),
		str(0x4D80, "testmkv"), str(0x5741, s.App), El(0x4461, binary.BigEndian.AppendUint64(nil, uint64(ns))))

	entries := [][]byte{El(0xAE, Uint(0xD7, 1), Uint(0x73C5, 1001), Uint(0x83, 2), str(0x86, "A_PCM/INT/LIT"),
		El(0xE1, float(0xB5, float64(s.Rate)), Uint(0x9F, 1), Uint(0x6264, 16)))}
	for i, t := range s.Tracks {
		e := [][]byte{Uint(0xD7, uint64(2+i)), Uint(0x73C5, uint64(1002+i)), Uint(0x83, 17), str(0x86, t.Codec)}
		if t.Codec == "S_TEXT/ASS" {
			e = append(e, str(0x63A2, "[Script Info]\nScriptType: v4.00+\n"))
		}
		switch {
		case t.Zlib:
			e = append(e, El(0x6D80, El(0x6240, El(0x5034, Uint(0x4254, 0)))))
		case t.Strip != nil:
			e = append(e, El(0x6D80, El(0x6240, El(0x5034, Uint(0x4254, 3), El(0x4255, t.Strip)))))
		}
		entries = append(entries, El(0xAE, e...))
	}
	tracks := El(0x1654AE6B, entries...)

	// The Clusters: the silence in pieces of 100 ms, the events between them.
	order := make([]int, len(s.Events))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return int(s.Events[a].At - s.Events[b].At) })
	layout := Layout{Blocks: make([]int64, len(s.Events)), Clusters: make([]int64, len(s.Events))}
	relative := make([]uint64, len(s.Events))
	frames := make([]int, len(s.Tracks))
	sizes := make([]int, len(s.Tracks))
	var clusters bytes.Buffer
	silence := make([]byte, s.Rate/10*2)
	next := 0
	block := func(track int, rel int64, flags byte, frame []byte) []byte {
		b := []byte{0x80 | byte(track), byte(uint16(rel) >> 8), byte(uint16(rel)), flags}
		return append(b, frame...)
	}
	total := int64(s.Seconds) * 1000
	for start := int64(0); start < total; start += int64(s.ClusterMs) {
		end := min(start+int64(s.ClusterMs), total)
		body := Uint(0xE7, uint64(start))
		var here []int
		for ms := start; ms < end; ms += 100 {
			for next < len(order) && s.Events[order[next]].At < ms+100 {
				i := order[next]
				ev := s.Events[i]
				next++
				t := s.Tracks[ev.Track]
				frame := []byte(ev.Text)
				frames[ev.Track]++
				sizes[ev.Track] += len(frame)
				switch {
				case t.Zlib:
					var z bytes.Buffer
					w := zlib.NewWriter(&z)
					_, _ = w.Write(frame)
					_ = w.Close()
					frame = z.Bytes()
				case t.Strip != nil:
					rest, ok := bytes.CutPrefix(frame, t.Strip)
					if !ok {
						panic(fmt.Sprintf("testmkv: %q does not start with the stripped bytes", ev.Text))
					}
					frame = rest
				}
				relative[i] = uint64(len(body))
				here = append(here, i)
				if ev.Duration == 0 {
					body = append(body, El(0xA3, block(2+ev.Track, ev.At-start, 0x80, frame))...)
				} else {
					body = append(body, El(0xA0, El(0xA1, block(2+ev.Track, ev.At-start, 0, frame)), Uint(0x9B, uint64(ev.Duration)))...)
				}
			}
			body = append(body, El(0xA3, block(1, ms-start, 0x80, silence))...)
		}
		cluster := El(0x1F43B675, body)
		at := int64(clusters.Len())
		for _, i := range here {
			layout.Clusters[i] = at
			layout.Blocks[i] = at + int64(len(cluster)-len(body)) + int64(relative[i])
		}
		clusters.Write(cluster)
	}

	seek := func(target uint32, at int64) []byte {
		return El(0x4DBB, El(0x53AB, id(target)), Uint(0x53AC, uint64(at)))
	}
	seekHead := func(infoAt, tracksAt, cuesAt, tagsAt int64) []byte {
		return El(0x114D9B74, seek(0x1549A966, infoAt), seek(0x1654AE6B, tracksAt), seek(0x1C53BB6B, cuesAt), seek(0x1254C367, tagsAt))
	}
	infoAt := int64(len(seekHead(0, 0, 0, 0)))
	tracksAt := infoAt + int64(len(info))
	clustersAt := tracksAt + int64(len(tracks))
	cuesAt := clustersAt + int64(clusters.Len())

	var points [][]byte
	for _, i := range order {
		e := Entry{Time: uint64(s.Events[i].At), Track: uint64(2 + s.Events[i].Track),
			Cluster: uint64(clustersAt + layout.Clusters[i]), Relative: relative[i]}
		if s.Index != nil && !s.Index(i, &e) {
			continue
		}
		points = append(points, El(0xBB, Uint(0xB3, e.Time), El(0xB7, Uint(0xF7, e.Track), Uint(0xF1, e.Cluster), Uint(0xF0, e.Relative))))
	}
	// One entry for the silence, so the file has an index of something even
	// when it has no events.
	points = append(points, El(0xBB, Uint(0xB3, 0), El(0xB7, Uint(0xF7, 1), Uint(0xF1, uint64(clustersAt)))))
	cues := El(0x1C53BB6B, points...)
	if s.NoIndex {
		cues = El(0xEC, make([]byte, 16))
	}
	tagsAt := cuesAt + int64(len(cues))

	var tagList [][]byte
	for i := range s.Tracks {
		n := frames[i]
		if s.Frames != nil {
			n = s.Frames(i, n)
		}
		simple := func(name, value string) []byte { return El(0x67C8, str(0x45A3, name), str(0x4487, value)) }
		tagList = append(tagList, El(0x7373, El(0x63C0, Uint(0x63C5, uint64(1002+i))),
			simple("NUMBER_OF_FRAMES", strconv.Itoa(n)), simple("NUMBER_OF_BYTES", strconv.Itoa(sizes[i])),
			simple("_STATISTICS_WRITING_APP", s.StatsApp), simple("_STATISTICS_WRITING_DATE_UTC", s.StatsDate)))
	}
	tags := El(0x1254C367, tagList...)
	if s.NoStats {
		tags = El(0xEC, make([]byte, 16))
	}

	body := bytes.Join([][]byte{seekHead(infoAt, tracksAt, cuesAt, tagsAt), info, tracks, clusters.Bytes(), cues, tags}, nil)
	head := El(0x1A45DFA3, Uint(0x4286, 1), Uint(0x42F7, 1), Uint(0x42F2, 4), Uint(0x42F3, 8), str(0x4282, "matroska"),
		Uint(0x4287, 4), Uint(0x4285, 2))
	segment := El(0x18538067, body)
	data := int64(len(head)) + int64(len(segment)-len(body))
	for i := range layout.Blocks {
		layout.Blocks[i] += data + clustersAt
		layout.Clusters[i] += data + clustersAt
	}
	layout.FirstCluster, layout.Cues = data+clustersAt, data+cuesAt
	return append(head, segment...), layout
}
