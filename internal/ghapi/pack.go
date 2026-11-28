package ghapi

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"io"

	"github.com/go-vcs/agentd/internal/objcache"
)

// A pack read by a client (gitformat-pack): "PACK", version 2 or 3, the object
// count, the entries, then the checksum of everything before it. An entry is a
// type and an inflated size (n-byte header: 3 bits of type, 4 of size, then 7
// bits a byte while the high bit is set) followed by a zlib stream. A delta
// entry carries a base first: OBJ_OFS_DELTA (6) a distance back to the start of
// an earlier entry, OBJ_REF_DELTA (7) the id of the base object; its zlib stream
// holds the delta (base size, result size, then copy and insert instructions).
//
// The pack is not trusted: every count, size and chain is bounded before
// memory is spent on it, the trailer is verified, and every object's id is
// recomputed from its resolved content (the caller's cache recomputes it again
// before it keeps anything).

const (
	packOfsDelta = 6
	packRefDelta = 7
)

// PackLimits bound what ParsePack will read and build.
type PackLimits struct {
	MaxObjects int   // entries in the pack
	MaxObject  int   // bytes of one resolved object
	MaxTotal   int64 // bytes of all inflated entries and all resolved objects, together
	MaxDepth   int   // longest chain of deltas
}

// DefaultPackLimits: 100000 objects, MaxObject (2 MiB) each, 64 MiB in all,
// delta chains of at most 64 (git writes at most 50 by default).
func DefaultPackLimits() PackLimits {
	return PackLimits{MaxObjects: 100000, MaxObject: MaxObject, MaxTotal: 64 << 20, MaxDepth: 64}
}

var (
	errPackBound = errors.New("pack: a bound was exceeded")
	errPackBad   = errors.New("pack: malformed")
)

type packEntry struct {
	off      int
	typ      int
	baseOff  int    // OBJ_OFS_DELTA: start of the base entry
	baseID   string // OBJ_REF_DELTA: id of the base
	data     []byte // inflated content, then (a delta) the resolved object
	kind     string
	id       string
	depth    int
	resolved bool
}

func (e *packEntry) isDelta() bool { return e.typ == packOfsDelta || e.typ == packRefDelta }

// ParsePack reads a whole pack and returns every object in it, deltas resolved,
// each with its recomputed id. idLen is 40 (sha1) or 64 (sha256).
func ParsePack(pack []byte, idLen int, lim PackLimits) ([]objcache.Object, error) {
	return parsePack(pack, idLen, lim, new(packStats))
}

// packStats counts the delta entries of a pack, by kind (for the tests).
type packStats struct{ ofs, ref int }

func parsePack(pack []byte, idLen int, lim PackLimits, st *packStats) ([]objcache.Object, error) {
	sum := 20
	if idLen == 64 {
		sum = 32
	} else if idLen != 40 {
		return nil, errPackBad
	}
	if len(pack) < 12+sum || string(pack[:4]) != "PACK" {
		return nil, errPackBad
	}
	if v := be32(pack[4:]); v != 2 && v != 3 {
		return nil, errPackBad
	}
	count := uint64(be32(pack[8:]))
	if count > uint64(lim.MaxObjects) {
		return nil, errPackBound
	}
	body, trailer := pack[:len(pack)-sum], pack[len(pack)-sum:]
	var got []byte
	if sum == 20 {
		h := sha1.Sum(body)
		got = h[:]
	} else {
		h := sha256.Sum256(body)
		got = h[:]
	}
	if !bytes.Equal(got, trailer) {
		return nil, errPackBad
	}

	entries := make([]*packEntry, 0, count)
	byOff := make(map[int]*packEntry, count)
	var declared int64
	var zr io.ReadCloser
	pos := 12
	for n := uint64(0); n < count; n++ {
		e := &packEntry{off: pos}
		if pos >= len(body) {
			return nil, errPackBad
		}
		c := body[pos]
		pos++
		e.typ = int(c >> 4 & 7)
		size := uint64(c & 15)
		for shift := uint(4); c&0x80 != 0; shift += 7 {
			if pos >= len(body) || shift > 28 {
				return nil, errPackBad
			}
			c = body[pos]
			pos++
			size |= uint64(c&0x7f) << shift
		}
		switch e.typ {
		case 1:
			e.kind = objcache.Commit
		case 2:
			e.kind = objcache.Tree
		case 3:
			e.kind = objcache.Blob
		case packOfsDelta:
			if pos >= len(body) {
				return nil, errPackBad
			}
			c = body[pos]
			pos++
			off := uint64(c & 0x7f)
			for i := 0; c&0x80 != 0; i++ {
				if pos >= len(body) || i >= 8 {
					return nil, errPackBad
				}
				c = body[pos]
				pos++
				off = (off+1)<<7 | uint64(c&0x7f)
			}
			if off == 0 || off > uint64(e.off) {
				return nil, errPackBad
			}
			e.baseOff = e.off - int(off)
			st.ofs++
		case packRefDelta:
			if pos+idLen/2 > len(body) {
				return nil, errPackBad
			}
			e.baseID = hexOf(body[pos : pos+idLen/2])
			pos += idLen / 2
			st.ref++
		default: // 0 and 5 are invalid, 4 (a tag) is never asked for
			return nil, errPackBad
		}
		// A delta's payload may be somewhat larger than the object it makes.
		bound := uint64(lim.MaxObject)
		if e.isDelta() {
			bound += uint64(lim.MaxObject)
		}
		if size > bound {
			return nil, errPackBound
		}
		if declared += int64(size); declared > lim.MaxTotal {
			return nil, errPackBound
		}
		br := bytes.NewReader(body[pos:])
		var err error
		if zr == nil {
			zr, err = zlib.NewReader(br)
		} else {
			err = zr.(zlib.Resetter).Reset(br, nil)
		}
		if err != nil {
			return nil, errPackBad
		}
		// size is within the per-object bound (checked above), so this allocation
		// is bounded; the stream must hold exactly size bytes, and its end (where
		// the checksum is verified) is read to prove it.
		out := make([]byte, size)
		var end [1]byte
		if _, err := io.ReadFull(zr, out); err != nil {
			return nil, errPackBad
		}
		if n, err := zr.Read(end[:]); n != 0 || err != io.EOF {
			return nil, errPackBad
		}
		// The stream ends where the next entry begins: a bytes.Reader is read a
		// byte at a time by the inflater, so nothing is consumed past its end.
		_ = zr.Close() // the checksum was verified by the read that hit EOF above
		pos = len(body) - br.Len()
		e.data = out
		entries = append(entries, e)
		byOff[e.off] = e
	}
	if pos != len(body) {
		return nil, errPackBad // bytes between the last entry and the checksum
	}
	return resolve(entries, byOff, idLen, lim)
}

func hexOf(b []byte) string {
	const hx = "0123456789abcdef"
	out := make([]byte, 2*len(b))
	for i, c := range b {
		out[2*i], out[2*i+1] = hx[c>>4], hx[c&15]
	}
	return string(out)
}

// resolve applies every delta to its base, in as many sweeps as a chain needs
// (a chain is at most MaxDepth long, so the sweeps are bounded too), and
// returns the objects with their ids.
func resolve(entries []*packEntry, byOff map[int]*packEntry, idLen int, lim PackLimits) ([]objcache.Object, error) {
	byID := make(map[string]*packEntry, len(entries))
	var total int64
	pending := 0
	for _, e := range entries {
		// ONE budget: every inflated byte held (delta payloads included) and every
		// resolved result count against MaxTotal, so the peak is MaxTotal, not twice
		// it. The inflated bytes were bounded by it already, before inflating.
		total += int64(len(e.data))
		if e.isDelta() {
			pending++
			continue
		}
		// idLen was checked by parsePack and the kind is one of three: ID cannot fail.
		id, _ := objcache.ID(idLen, e.kind, e.data)
		e.id, e.resolved = id, true
		byID[id] = e
	}
	// A chain of MaxDepth deltas resolves in at most MaxDepth+1 sweeps; what is
	// left after that is a cycle or a base that is not in the pack.
	for sweep := 0; pending > 0 && sweep <= lim.MaxDepth+1; sweep++ {
		for _, e := range entries {
			if e.resolved {
				continue
			}
			var base *packEntry
			if e.typ == packOfsDelta {
				base = byOff[e.baseOff]
			} else {
				base = byID[e.baseID]
			}
			if base == nil || !base.resolved {
				continue
			}
			if e.depth = base.depth + 1; e.depth > lim.MaxDepth {
				return nil, errPackBound
			}
			res, err := applyDelta(base.data, e.data, lim.MaxObject, lim.MaxTotal-total)
			if err != nil {
				return nil, err
			}
			total += int64(len(res))
			e.data, e.kind = res, base.kind
			id, _ := objcache.ID(idLen, e.kind, e.data)
			e.id, e.resolved = id, true
			byID[id] = e
			pending--
		}
	}
	if pending > 0 {
		return nil, errPackBad // a base that is not in the pack, or a cycle
	}
	out := make([]objcache.Object, len(entries))
	for i, e := range entries {
		out[i] = objcache.Object{ID: e.id, Kind: e.kind, Data: e.data}
	}
	return out, nil
}

// deltaSize reads one size of a delta header: 7 bits a byte, low first.
func deltaSize(d []byte, i int) (uint64, int, bool) {
	var v uint64
	for shift := uint(0); ; shift += 7 {
		if i >= len(d) || shift > 28 {
			return 0, 0, false
		}
		c := d[i]
		i++
		v |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return v, i, true
		}
	}
}

// applyDelta builds the object a delta describes. The result size is read from
// the header and checked against maxResult and the room left before anything is
// allocated, and no instruction may write past it, so the work is bounded by it.
func applyDelta(base, delta []byte, maxResult int, room int64) ([]byte, error) {
	bs, i, ok1 := deltaSize(delta, 0)
	rs, i, ok2 := deltaSize(delta, i)
	if !ok1 || !ok2 || bs != uint64(len(base)) {
		return nil, errPackBad
	}
	if rs > uint64(maxResult) || int64(rs) > room {
		return nil, errPackBound
	}
	out := make([]byte, 0, rs)
	for i < len(delta) {
		op := delta[i]
		i++
		if op&0x80 != 0 { // copy from the base: offset and size, each in up to 4 and 3 bytes
			var off, n uint64
			for b := uint(0); b < 4; b++ {
				if op&(1<<b) != 0 {
					if i >= len(delta) {
						return nil, errPackBad
					}
					off |= uint64(delta[i]) << (8 * b)
					i++
				}
			}
			for b := uint(0); b < 3; b++ {
				if op&(0x10<<b) != 0 {
					if i >= len(delta) {
						return nil, errPackBad
					}
					n |= uint64(delta[i]) << (8 * b)
					i++
				}
			}
			if n == 0 {
				n = 0x10000
			}
			if off > uint64(len(base)) || n > uint64(len(base))-off || n > rs-uint64(len(out)) {
				return nil, errPackBad
			}
			out = append(out, base[off:off+n]...)
		} else if op != 0 { // insert the next op bytes
			n := int(op)
			if n > len(delta)-i || uint64(n) > rs-uint64(len(out)) {
				return nil, errPackBad
			}
			out = append(out, delta[i:i+n]...)
			i += n
		} else {
			return nil, errPackBad // opcode 0 is reserved
		}
	}
	if uint64(len(out)) != rs {
		return nil, errPackBad
	}
	return out, nil
}
