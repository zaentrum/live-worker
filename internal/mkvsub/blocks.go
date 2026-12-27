package mkvsub

import (
	"bytes"
	"cmp"
	"compress/zlib"
	"io"
	"slices"
	"sync"
	"sync/atomic"
)

// Block is one block of a subtitle track.
type Block struct {
	// Cluster is where the block's Cluster starts in the file, End where the
	// block's own element ends: blocks in file order have ascending End.
	Cluster, End int64
	// PTS is the block's presentation time in timestamp units (Scale), and
	// HasPTS whether it has one, as libavformat sees it.
	PTS    int64
	HasPTS bool
	// Duration is in timestamp units, 0 without one.
	Duration int64
	// Data is the frame, the track's content encodings undone.
	Data []byte
}

// position is where the index says a block is.
type position struct{ cluster, relative uint64 }

// Blocks are every block of the n-th subtitle track in file order, read by the
// index; ErrUnproven when the file does not prove that the index names them
// all.
func (f *File) Blocks(n int) ([]Block, error) {
	subs, err := f.subtitles()
	if err != nil {
		return nil, err
	}
	if n < 0 || n >= len(subs) {
		return nil, unproven("no subtitle track %d", n)
	}
	t := subs[n]
	if err := t.readable(); err != nil {
		return nil, err
	}
	frames, size, err := f.statsOf(t)
	if err != nil {
		return nil, err
	}
	if frames > maxSubtitles {
		return nil, unproven("%d blocks", frames)
	}
	pos, err := f.positions(t.number)
	if err != nil {
		return nil, err
	}
	// The first proof, before a block is read: as many places as blocks.
	if uint64(len(pos)) != frames {
		return nil, unproven("the index names %d blocks, the track has %d", len(pos), frames)
	}
	blocks, stored, err := f.readBlocks(t, pos)
	if err != nil {
		return nil, err
	}
	// The second: each place held a block of the track, and their bytes are
	// the track's.
	if stored != size {
		return nil, unproven("the indexed blocks hold %d bytes, the track %d", stored, size)
	}
	slices.SortFunc(blocks, func(a, b Block) int { return cmp.Compare(a.End, b.End) })
	return blocks, nil
}

// readable says whether the track's blocks are read here as libavformat reads
// them.
func (t *track) readable() error {
	switch {
	case codecName(t.codecID) == "":
		return unproven("codec %s", t.codecID)
	case t.timeScale != 1:
		return unproven("a track timestamp scale")
	case t.codecDelay != 0:
		return unproven("a codec delay")
	case len(t.encodings) > 1:
		return unproven("%d content encodings", len(t.encodings))
	}
	for _, e := range t.encodings {
		if e.scope&1 != 0 && (e.kind != 0 || (e.algo != 0 && e.algo != 3)) {
			return unproven("content encoding %d/%d", e.kind, e.algo)
		}
	}
	return nil
}

// positions are the distinct places the index names for the track's blocks,
// ordered.
func (f *File) positions(number uint64) ([]position, error) {
	if f.cues == nil {
		return nil, unproven("no index")
	}
	seen := map[position]bool{}
	err := children(f.cues, func(id uint32, data []byte) error {
		if id != idCuePoint {
			return nil
		}
		return children(data, func(id uint32, data []byte) error {
			if id != idCueTrackPositions {
				return nil
			}
			var tr uint64
			var p position
			cluster := false
			if err := children(data, func(id uint32, data []byte) (err error) {
				switch id {
				case idCueTrack:
					tr, err = uintOf(data)
				case idCueClusterPos:
					p.cluster, err = uintOf(data)
					cluster = true
				case idCueRelativePos:
					p.relative, err = uintOf(data)
				}
				return err
			}); err != nil {
				return err
			}
			if tr != number {
				return nil
			}
			// A Cluster's Timestamp comes first: no block is at 0.
			if !cluster || p.relative == 0 {
				return unproven("an index entry without the block's place")
			}
			if p.cluster >= uint64(f.segmentEnd-f.segment) || p.relative >= uint64(f.size) {
				return unproven("an index entry past the end of the file")
			}
			seen[p] = true
			if len(seen) > maxSubtitles {
				return unproven("an index of more than %d blocks", maxSubtitles)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	out := make([]position, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b position) int {
		if c := cmp.Compare(a.cluster, b.cluster); c != 0 {
			return c
		}
		return cmp.Compare(a.relative, b.relative)
	})
	return out, nil
}

// readBlocks reads the blocks at pos, the Clusters side by side, and says how
// many bytes their frames hold.
func (f *File) readBlocks(t *track, pos []position) ([]Block, uint64, error) {
	var groups [][]position
	for from, i := 0, 1; i <= len(pos); i++ {
		if i == len(pos) || pos[i].cluster != pos[from].cluster {
			groups = append(groups, pos[from:i])
			from = i
		}
	}
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		next   atomic.Int64
		out    = make([]Block, 0, len(pos))
		total  uint64
		failed error
	)
	stop := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return failed != nil
	}
	for range max(1, min(f.o.Parallel, len(groups))) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop() {
				i := next.Add(1) - 1
				if i >= int64(len(groups)) {
					return
				}
				err := f.readCluster(t, groups[i], func(b Block) error {
					mu.Lock()
					defer mu.Unlock()
					total += uint64(len(b.Data))
					if total > maxData {
						return unproven("subtitles of more than %d bytes", maxData)
					}
					out = append(out, b)
					return nil
				})
				if err != nil {
					mu.Lock()
					if failed == nil {
						failed = err
					}
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	if failed != nil {
		return nil, 0, failed
	}
	return out, total, nil
}

// window is the last read of a Cluster's bytes.
type window struct {
	f   *File
	at  int64
	buf []byte
}

// bytes are the n bytes at pos, of the last read when it holds them.
func (w *window) bytes(pos, n int64) ([]byte, error) {
	if pos < 0 || n < 0 || n > w.f.size-pos {
		return nil, unproven("%d bytes at %d past the end of the file", n, pos)
	}
	if pos < w.at || pos+n > w.at+int64(len(w.buf)) {
		b, err := w.f.readAt(pos, max(n, blockRead))
		if err != nil {
			return nil, err
		}
		w.at, w.buf = pos, b
	}
	return w.buf[pos-w.at:][:n], nil
}

// element is the header of the element at pos.
func (w *window) element(pos int64) (header, error) {
	b, err := w.bytes(pos, min(12, w.f.size-pos))
	if err != nil {
		return header{}, err
	}
	h, ok := readHeader(b)
	if !ok || h.size < 0 {
		return header{}, unproven("no element of a known size at %d", pos)
	}
	return h, nil
}

// readCluster reads the Cluster of the places ps, its timestamp and its
// blocks there.
func (f *File) readCluster(t *track, ps []position, add func(Block) error) error {
	w := &window{f: f}
	at := f.segment + int64(ps[0].cluster)
	h, err := w.element(at)
	if err != nil {
		return err
	}
	if h.id != idCluster {
		return unproven("no Cluster at %d", at)
	}
	data := at + int64(h.hlen)
	end := data + h.size
	// The timestamp stands before the Cluster's blocks.
	ts, found := int64(0), false
	for p, n := data, 0; !found && p < end && n < maxClusterHead; n++ {
		c, err := w.element(p)
		if err != nil {
			return err
		}
		if c.id == idSimpleBlock || c.id == idBlockGroup || c.size > end-p {
			break
		}
		if c.id == idTimestamp {
			if c.size > 8 {
				break
			}
			b, err := w.bytes(p+int64(c.hlen), c.size)
			if err != nil {
				return err
			}
			v, err := uintOf(b)
			if err != nil || v > 1<<62 {
				return unproven("a Cluster timestamp at %d", p)
			}
			ts, found = int64(v), true
		}
		p += int64(c.hlen) + c.size
	}
	if !found {
		return unproven("a Cluster at %d without a timestamp", at)
	}
	for _, p := range ps {
		if p.relative >= uint64(end-data) {
			return unproven("a block place past its Cluster at %d", at)
		}
		b, err := f.readBlock(w, t, data+int64(p.relative), end, ts)
		if err != nil {
			return err
		}
		b.Cluster = at
		if err := add(b); err != nil {
			return err
		}
	}
	return nil
}

// readBlock reads the SimpleBlock or BlockGroup at pos, in a Cluster that
// ends at end with the timestamp ts.
func (f *File) readBlock(w *window, t *track, pos, end, ts int64) (Block, error) {
	h, err := w.element(pos)
	if err != nil {
		return Block{}, err
	}
	if (h.id != idSimpleBlock && h.id != idBlockGroup) || h.size > maxBlock || h.size > end-pos-int64(h.hlen) {
		return Block{}, unproven("no block at %d", pos)
	}
	payload, err := w.bytes(pos+int64(h.hlen), h.size)
	if err != nil {
		return Block{}, err
	}
	block, duration := payload, uint64(0)
	if h.id == idBlockGroup {
		block = nil
		if err := children(payload, func(id uint32, data []byte) (err error) {
			switch id {
			case idBlock:
				block = data
			case idBlockDuration:
				duration, err = uintOf(data)
			}
			return err
		}); err != nil {
			return Block{}, err
		}
	}
	number, n, _ := vint(block)
	if n == 0 || number != t.number || len(block) < n+3 {
		return Block{}, unproven("the block at %d is not the track's", pos)
	}
	rel := int64(int16(uint16(block[n])<<8 | uint16(block[n+1])))
	if block[n+2]&0x06 != 0 {
		return Block{}, unproven("a laced subtitle block at %d", pos)
	}
	data, err := t.decode(block[n+3:])
	if err != nil {
		return Block{}, err
	}
	b := Block{Data: data, End: pos + int64(h.hlen) + h.size}
	if rel >= 0 || ts >= -rel {
		b.PTS, b.HasPTS = ts+rel, true
	}
	if duration > 1<<62 {
		return Block{}, unproven("a block duration at %d", pos)
	}
	b.Duration = int64(duration)
	if b.Duration == 0 && t.defaultDuration != 0 {
		b.Duration = int64(min(t.defaultDuration, 1<<62) / uint64(f.scale))
	}
	return b, nil
}

// decode is a copy of the frame with the track's content encoding undone.
func (t *track) decode(frame []byte) ([]byte, error) {
	if len(t.encodings) == 0 || t.encodings[0].scope&1 == 0 {
		return bytes.Clone(frame), nil
	}
	e := t.encodings[0]
	if e.algo == 3 { // header stripping: the bytes taken off every frame
		if len(e.settings)+len(frame) > maxBlock {
			return nil, unproven("a frame of more than %d bytes", maxBlock)
		}
		return append(bytes.Clone(e.settings), frame...), nil
	}
	zr, err := zlib.NewReader(bytes.NewReader(frame))
	if err != nil {
		return nil, unproven("zlib: %v", err)
	}
	out, err := io.ReadAll(io.LimitReader(zr, maxBlock+1))
	if err != nil {
		return nil, unproven("zlib: %v", err)
	}
	if len(out) > maxBlock {
		return nil, unproven("a frame that inflates past %d bytes", maxBlock)
	}
	return out, nil
}
