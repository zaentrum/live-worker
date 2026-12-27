package mkvsub

import (
	"encoding/binary"
	"math"
)

// Element IDs of the Matroska schema (RFC 9559) this package reads, the
// length marker bits kept, as the specification writes them.
const (
	idEBML     = 0x1A45DFA3
	idDocType  = 0x4282
	idSegment  = 0x18538067
	idSeekHead = 0x114D9B74
	idSeek     = 0x4DBB
	idSeekID   = 0x53AB
	idSeekPos  = 0x53AC
	idInfo     = 0x1549A966
	idTSScale  = 0x2AD7B1
	idDateUTC  = 0x4461
	idWriting  = 0x5741
	idTracks   = 0x1654AE6B
	idCluster  = 0x1F43B675
	idCues     = 0x1C53BB6B
	idTags     = 0x1254C367

	idTrackEntry      = 0xAE
	idTrackNumber     = 0xD7
	idTrackUID        = 0x73C5
	idTrackType       = 0x83
	idCodecID         = 0x86
	idCodecDelay      = 0x56AA
	idDefaultDuration = 0x23E383
	idTrackTSScale    = 0x23314F
	idContentEncs     = 0x6D80
	idContentEnc      = 0x6240
	idContentEncScope = 0x5032
	idContentEncType  = 0x5033
	idContentComp     = 0x5034
	idContentCompAlgo = 0x4254
	idContentCompSet  = 0x4255
	idContentEncrypt  = 0x5035

	idCuePoint          = 0xBB
	idCueTrackPositions = 0xB7
	idCueTrack          = 0xF7
	idCueClusterPos     = 0xF1
	idCueRelativePos    = 0xF0

	idTag         = 0x7373
	idTargets     = 0x63C0
	idTagTrackUID = 0x63C5
	idSimpleTag   = 0x67C8
	idTagName     = 0x45A3
	idTagString   = 0x4487

	idTimestamp     = 0xE7
	idSimpleBlock   = 0xA3
	idBlockGroup    = 0xA0
	idBlock         = 0xA1
	idBlockDuration = 0x9B
)

// header is an element's header: its ID, the length of the ID and size, and
// the size of its payload (-1: unknown).
type header struct {
	id   uint32
	hlen int
	size int64
}

// vint reads a variable-length integer at the start of b: its bytes with the
// marker taken off, its length, and whether every value bit is set. n is 0
// when b does not hold one.
func vint(b []byte) (v uint64, n int, allOnes bool) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, false
	}
	n = 1
	for mask := byte(0x80); b[0]&mask == 0; mask >>= 1 {
		n++
	}
	if len(b) < n {
		return 0, 0, false
	}
	v = uint64(b[0] & (0xFF >> n))
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[i])
	}
	return v, n, v == 1<<(7*n)-1
}

// readHeader reads the header of the element at the start of b; ok false when
// b does not hold one.
func readHeader(b []byte) (header, bool) {
	if len(b) == 0 || b[0] < 0x10 { // an ID is 1 to 4 bytes
		return header{}, false
	}
	n := 1
	for mask := byte(0x80); b[0]&mask == 0; mask >>= 1 {
		n++
	}
	if len(b) < n {
		return header{}, false
	}
	var id uint32
	for _, c := range b[:n] {
		id = id<<8 | uint32(c)
	}
	v, m, unknown := vint(b[n:])
	switch {
	case m == 0:
		return header{}, false
	case unknown:
		return header{id: id, hlen: n + m, size: -1}, true
	case v > math.MaxInt64/4:
		return header{}, false
	}
	return header{id: id, hlen: n + m, size: int64(v)}, true
}

// children calls fn with each child of a master element's payload, which
// holds its children whole.
func children(payload []byte, fn func(id uint32, data []byte) error) error {
	for len(payload) > 0 {
		h, ok := readHeader(payload)
		if !ok || h.size < 0 || int64(len(payload)-h.hlen) < h.size {
			return unproven("an element overruns its parent")
		}
		end := h.hlen + int(h.size)
		if err := fn(h.id, payload[h.hlen:end]); err != nil {
			return err
		}
		payload = payload[end:]
	}
	return nil
}

// uintOf is an unsigned integer element's value.
func uintOf(b []byte) (uint64, error) {
	if len(b) > 8 {
		return 0, unproven("an unsigned integer of %d bytes", len(b))
	}
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return v, nil
}

// floatOf is a float element's value.
func floatOf(b []byte) (float64, error) {
	switch len(b) {
	case 0:
		return 0, nil
	case 4:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(b))), nil
	case 8:
		return math.Float64frombits(binary.BigEndian.Uint64(b)), nil
	}
	return 0, unproven("a float of %d bytes", len(b))
}

// stringOf is a string element's value without its zero padding.
func stringOf(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
