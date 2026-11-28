package ghapi

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"testing"

	"github.com/go-vcs/agentd/internal/objcache"
)

// ---- a pack writer, for the packs git does not write ----

type packWriter struct {
	b     bytes.Buffer
	count uint32
}

func zl(data []byte) []byte {
	var b bytes.Buffer
	w := zlib.NewWriter(&b)
	w.Write(data)
	w.Close()
	return b.Bytes()
}

// entryHdr is the n-byte type and size header of a pack entry.
func entryHdr(typ int, size int) []byte {
	c := byte(typ<<4 | size&15)
	size >>= 4
	var out []byte
	for size > 0 {
		out = append(out, c|0x80)
		c = byte(size & 0x7f)
		size >>= 7
	}
	return append(out, c)
}

// ofsEnc is git's offset encoding of OBJ_OFS_DELTA.
func ofsEnc(off int) []byte {
	out := []byte{byte(off & 0x7f)}
	for off >>= 7; off > 0; off >>= 7 {
		off--
		out = append([]byte{byte(0x80 | off&0x7f)}, out...)
	}
	return out
}

func (p *packWriter) at() int { return 12 + p.b.Len() }

func (p *packWriter) obj(typ int, data []byte) int {
	at := p.at()
	p.b.Write(entryHdr(typ, len(data)))
	p.b.Write(zl(data))
	p.count++
	return at
}

func (p *packWriter) ofs(baseAt int, delta []byte) int {
	at := p.at()
	p.b.Write(entryHdr(packOfsDelta, len(delta)))
	p.b.Write(ofsEnc(at - baseAt))
	p.b.Write(zl(delta))
	p.count++
	return at
}

func (p *packWriter) ref(baseID string, delta []byte) int {
	at := p.at()
	p.b.Write(entryHdr(packRefDelta, len(delta)))
	raw := make([]byte, len(baseID)/2)
	for i := range raw {
		raw[i] = hexVal(baseID[2*i])<<4 | hexVal(baseID[2*i+1])
	}
	p.b.Write(raw)
	p.b.Write(zl(delta))
	p.count++
	return at
}

func hexVal(c byte) byte {
	if c >= 'a' {
		return c - 'a' + 10
	}
	return c - '0'
}

// bytes returns the pack with its header and a correct sha-1 trailer; count
// overrides the header's object count when it is >= 0.
func (p *packWriter) bytes(count int64) []byte {
	var h [12]byte
	copy(h[:], "PACK")
	binary.BigEndian.PutUint32(h[4:], 2)
	n := p.count
	if count >= 0 {
		n = uint32(count)
	}
	binary.BigEndian.PutUint32(h[8:], n)
	body := append(h[:], p.b.Bytes()...)
	sum := sha1.Sum(body)
	return append(body, sum[:]...)
}

func sizeVar(n int) []byte {
	var out []byte
	for {
		c := byte(n & 0x7f)
		n >>= 7
		if n == 0 {
			return append(out, c)
		}
		out = append(out, c|0x80)
	}
}

// copyAll is a delta that makes base into base + tail.
func copyAll(base, tail []byte) []byte {
	d := append(sizeVar(len(base)), sizeVar(len(base)+len(tail))...)
	// copy offset 0, size len(base): flags for size bytes
	op := byte(0x80)
	var args []byte
	for i := 0; i < 3; i++ {
		if b := byte(len(base) >> (8 * i)); b != 0 {
			op |= 0x10 << i
			args = append(args, b)
		}
	}
	d = append(d, op)
	d = append(d, args...)
	for len(tail) > 0 {
		n := min(len(tail), 127)
		d = append(d, byte(n))
		d = append(d, tail[:n]...)
		tail = tail[n:]
	}
	return d
}

func gitID(kind string, data []byte) string {
	id, _ := objcache.ID(40, kind, data)
	return id
}

func sortedIDs(objs []objcache.Object) []string {
	ids := make([]string, len(objs))
	for i, o := range objs {
		ids[i] = o.ID
	}
	sort.Strings(ids)
	return ids
}

// ---- the packs git writes ----

func TestParsePackGit(t *testing.T) {
	for _, name := range []string{"ofs", "ref"} {
		pack, err := os.ReadFile(filepath.Join("testdata", "packs", name+".pack"))
		if err != nil {
			t.Fatal(err)
		}
		idsRaw, err := os.ReadFile(filepath.Join("testdata", "packs", name+".ids"))
		if err != nil {
			t.Fatal(err)
		}
		want := strings.Fields(string(idsRaw))
		sort.Strings(want)
		var st packStats
		objs, err := parsePack(pack, 40, DefaultPackLimits(), &st)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := sortedIDs(objs)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: ids differ from `git rev-list --objects`:\n%v\n%v", name, got, want)
		}
		if name == "ofs" && (st.ofs == 0 || st.ref != 0) || name == "ref" && (st.ref == 0 || st.ofs != 0) {
			t.Errorf("%s: the pack holds %d ofs and %d ref deltas: the fixture no longer exercises its delta kind", name, st.ofs, st.ref)
		}
	}
}

// ---- built packs ----

func TestParsePackBuilt(t *testing.T) {
	base := bytes.Repeat([]byte("0123456789abcdef"), 20)
	tail := []byte("a tail the delta inserts")
	want := append(append([]byte{}, base...), tail...)

	var p packWriter
	b0 := p.obj(3, base)
	d1 := p.ofs(b0, copyAll(base, tail))
	// a delta of a delta: its base is the first delta's result
	p.ofs(d1, copyAll(want, []byte("!")))
	p.ref(gitID("blob", base), copyAll(base, []byte("by id")))
	objs, err := ParsePack(p.bytes(-1), 40, DefaultPackLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 4 {
		t.Fatalf("%d objects", len(objs))
	}
	for i, w := range [][]byte{base, want, append(append([]byte{}, want...), '!'), append(append([]byte{}, base...), "by id"...)} {
		if !bytes.Equal(objs[i].Data, w) || objs[i].Kind != "blob" || objs[i].ID != gitID("blob", w) {
			t.Errorf("object %d: %q (%s %s)", i, objs[i].Data, objs[i].Kind, objs[i].ID)
		}
	}
}

// A REF_DELTA whose base comes later in the pack is resolved all the same.
func TestParsePackRefDeltaBeforeItsBase(t *testing.T) {
	base := []byte("the base object\n")
	var p packWriter
	p.ref(gitID("blob", base), copyAll(base, []byte("more")))
	p.obj(3, base)
	objs, err := ParsePack(p.bytes(-1), 40, DefaultPackLimits())
	if err != nil || len(objs) != 2 || string(objs[0].Data) != "the base object\nmore" {
		t.Fatalf("%v %v", objs, err)
	}
}

func TestParsePackRefusals(t *testing.T) {
	base := []byte("the base object\n")
	good := func() *packWriter {
		p := &packWriter{}
		p.obj(3, base)
		return p
	}
	cases := []struct {
		name string
		pack func() []byte
		want error
	}{
		{"short", func() []byte { return []byte("PACK") }, errPackBad},
		{"version", func() []byte {
			b := good().bytes(-1)
			b[7] = 9
			return b
		}, errPackBad},
		{"trailer", func() []byte {
			b := good().bytes(-1)
			b[len(b)-1] ^= 1
			return b
		}, errPackBad},
		{"count too low", func() []byte { return good().bytes(0) }, errPackBad},
		{"count too high", func() []byte { return good().bytes(2) }, errPackBad},
		{"tag", func() []byte {
			p := &packWriter{}
			p.obj(4, []byte("tag"))
			return p.bytes(-1)
		}, errPackBad},
		{"type 0", func() []byte {
			p := &packWriter{}
			p.obj(0, []byte("x"))
			return p.bytes(-1)
		}, errPackBad},
		{"ref delta to a missing base", func() []byte {
			p := &packWriter{}
			p.ref(strings.Repeat("ab", 20), copyAll(base, []byte("x")))
			return p.bytes(-1)
		}, errPackBad},
		{"ofs delta to nowhere", func() []byte {
			p := &packWriter{}
			p.obj(3, base)
			p.ofs(5, copyAll(base, []byte("x"))) // 5 is inside the header
			return p.bytes(-1)
		}, errPackBad},
		{"delta base size lies", func() []byte {
			p := &packWriter{}
			b0 := p.obj(3, base)
			p.ofs(b0, copyAll(base[1:], []byte("x")))
			return p.bytes(-1)
		}, errPackBad},
		{"delta copies past the base", func() []byte {
			p := &packWriter{}
			b0 := p.obj(3, base)
			d := append(sizeVar(len(base)), sizeVar(5)...)
			d = append(d, 0x80|0x01|0x10, 100, 5) // copy 5 bytes from offset 100
			p.ofs(b0, d)
			return p.bytes(-1)
		}, errPackBad},
		{"delta result shorter than it says", func() []byte {
			p := &packWriter{}
			b0 := p.obj(3, base)
			d := append(sizeVar(len(base)), sizeVar(9)...)
			d = append(d, 2, 'a', 'b')
			p.ofs(b0, d)
			return p.bytes(-1)
		}, errPackBad},
		{"delta opcode 0", func() []byte {
			p := &packWriter{}
			b0 := p.obj(3, base)
			d := append(sizeVar(len(base)), sizeVar(1)...)
			d = append(d, 0)
			p.ofs(b0, d)
			return p.bytes(-1)
		}, errPackBad},
		{"bytes after the last entry", func() []byte {
			p := good()
			p.b.WriteByte(0)
			return p.bytes(-1)
		}, errPackBad},
		{"a cycle of ref deltas", func() []byte {
			p := &packWriter{}
			a, b := []byte("a"), []byte("b")
			p.ref(gitID("blob", b), copyAll(a, nil))
			p.ref(gitID("blob", a), copyAll(b, nil))
			return p.bytes(-1)
		}, errPackBad},
	}
	for _, c := range cases {
		if _, err := ParsePack(c.pack(), 40, DefaultPackLimits()); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := ParsePack(good().bytes(-1), 7, DefaultPackLimits()); err == nil {
		t.Error("an id length of 7 was accepted")
	}
}

// ---- bombs: each must be REFUSED, under a memory limit ----

// underMemoryLimit runs f with the Go heap limited to 256 MiB and checks that
// it did not allocate anywhere near what the bomb claims.
func underMemoryLimit(t *testing.T, f func()) {
	t.Helper()
	old := debug.SetMemoryLimit(256 << 20)
	defer debug.SetMemoryLimit(old)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 200<<20 {
		t.Errorf("the refusal cost %d MiB of allocations", got>>20)
	}
}

// A chain of deltas deeper than the bound.
func TestBombDeltaChain(t *testing.T) {
	lim := DefaultPackLimits()
	base := []byte("seed")
	var p packWriter
	at := p.obj(3, base)
	cur := base
	for i := 0; i < lim.MaxDepth+1; i++ {
		d := copyAll(cur, []byte("x"))
		at = p.ofs(at, d)
		cur = append(append([]byte{}, cur...), 'x')
	}
	underMemoryLimit(t, func() {
		if _, err := ParsePack(p.bytes(-1), 40, lim); !errors.Is(err, errPackBound) {
			t.Fatalf("a chain of %d deltas: %v", lim.MaxDepth+1, err)
		}
	})
	// one link fewer is fine
	var q packWriter
	at = q.obj(3, base)
	cur = base
	for i := 0; i < lim.MaxDepth; i++ {
		at = q.ofs(at, copyAll(cur, []byte("x")))
		cur = append(append([]byte{}, cur...), 'x')
	}
	if _, err := ParsePack(q.bytes(-1), 40, lim); err != nil {
		t.Fatalf("a chain of exactly %d deltas: %v", lim.MaxDepth, err)
	}
}

// A delta whose header claims a result of 1 GiB, and one whose copies would
// repeat the base until it is: refused before the result is allocated.
func TestBombDeltaResult(t *testing.T) {
	base := bytes.Repeat([]byte{'z'}, 60000)
	var p packWriter
	b0 := p.obj(3, base)
	d := append(sizeVar(len(base)), sizeVar(1<<30)...)
	d = append(d, 0x80|0x10|0x20|0x40, 0x60, 0xea, 0)
	p.ofs(b0, d)
	underMemoryLimit(t, func() {
		if _, err := ParsePack(p.bytes(-1), 40, DefaultPackLimits()); !errors.Is(err, errPackBound) {
			t.Fatalf("a 1 GiB delta result: %v", err)
		}
	})
	// Within the per-object bound but past what the pack may build in all.
	lim := DefaultPackLimits()
	lim.MaxTotal = 3 << 20
	var q packWriter
	b0 = q.obj(3, base)
	for i := 0; i < 4; i++ {
		q.ofs(b0, copyAll(base, bytes.Repeat([]byte{'y'}, 1)))
	}
	big := bytes.Repeat([]byte("0123456789"), 100000) // 1 MB
	b1 := q.obj(3, big)
	q.ofs(b1, copyAll(big, []byte("1")))
	q.ofs(b1, copyAll(big, []byte("2")))
	q.ofs(b1, copyAll(big, []byte("3")))
	if _, err := ParsePack(q.bytes(-1), 40, lim); !errors.Is(err, errPackBound) {
		t.Fatalf("results past MaxTotal: %v", err)
	}
}

// An entry that says it is 10 bytes and inflates to 200 MB, and many entries
// each within the object bound whose sum is not.
func TestBombInflate(t *testing.T) {
	var p packWriter
	p.b.Write(entryHdr(3, 10))
	p.b.Write(zl(bytes.Repeat([]byte{0}, 200<<20)))
	p.count++
	underMemoryLimit(t, func() {
		if _, err := ParsePack(p.bytes(-1), 40, DefaultPackLimits()); !errors.Is(err, errPackBad) {
			t.Fatalf("an inflate bomb: %v", err)
		}
	})
	// 40 objects of 2 MiB, 80 MiB declared against a 64 MiB total.
	var q packWriter
	blob := bytes.Repeat([]byte{'q'}, MaxObject)
	for i := 0; i < 40; i++ {
		q.obj(3, append([]byte{byte(i)}, blob[1:]...))
	}
	underMemoryLimit(t, func() {
		if _, err := ParsePack(q.bytes(-1), 40, DefaultPackLimits()); !errors.Is(err, errPackBound) {
			t.Fatalf("40 objects of %d bytes: %v", MaxObject, err)
		}
	})
	// One entry that declares more than an object may hold.
	var r packWriter
	r.b.Write(entryHdr(3, MaxObject+1))
	r.b.Write(zl([]byte("x")))
	r.count++
	if _, err := ParsePack(r.bytes(-1), 40, DefaultPackLimits()); !errors.Is(err, errPackBound) {
		t.Fatalf("an entry declaring %d bytes: %v", MaxObject+1, err)
	}
}

// A header that promises more objects than the bound, with nothing behind it.
func TestBombTooManyObjects(t *testing.T) {
	var p packWriter
	p.obj(3, []byte("x"))
	for _, n := range []int64{int64(DefaultPackLimits().MaxObjects) + 1, 1 << 31, 1<<32 - 1} {
		underMemoryLimit(t, func() {
			if _, err := ParsePack(p.bytes(n), 40, DefaultPackLimits()); !errors.Is(err, errPackBound) {
				t.Fatalf("%d objects: %v", n, err)
			}
		})
	}
	// and a pack really holding more than the bound
	lim := DefaultPackLimits()
	lim.MaxObjects = 100
	var q packWriter
	for i := 0; i < 101; i++ {
		q.obj(3, []byte{byte(i)})
	}
	if _, err := ParsePack(q.bytes(-1), 40, lim); !errors.Is(err, errPackBound) {
		t.Fatalf("101 objects: %v", err)
	}
	lim.MaxObjects = 101
	if _, err := ParsePack(q.bytes(-1), 40, lim); err != nil {
		t.Fatalf("101 objects within a bound of 101: %v", err)
	}
}

// ---- the fuzzer: a harness that always reaches the inflate and delta code ----

// fixPack turns any bytes into a pack the parser will look inside: the header
// and the trailer are recomputed, so the checks that would refuse nearly every
// mutation up front (magic, checksum) cannot hide the code behind them. The
// count is the first byte, modulo 12; the rest is the entries.
func fixPack(data []byte) []byte {
	if len(data) == 0 {
		data = []byte{0}
	}
	n := uint32(data[0]) % 12
	h := make([]byte, 12, 12+len(data)+20)
	copy(h, "PACK")
	binary.BigEndian.PutUint32(h[4:], 2)
	binary.BigEndian.PutUint32(h[8:], n)
	body := append(h, data[1:]...)
	sum := sha1.Sum(body)
	return append(body, sum[:]...)
}

func FuzzParsePack(f *testing.F) {
	for _, name := range []string{"ofs", "ref"} {
		b, err := os.ReadFile(filepath.Join("testdata", "packs", name+".pack"))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b[:len(b)-20]) // as a whole pack, trailer dropped
		f.Add(append([]byte{byte(b[11])}, b[12:len(b)-20]...))
	}
	base := []byte("the base object\n")
	var p packWriter
	b0 := p.obj(3, base)
	p.ofs(b0, copyAll(base, []byte("tail")))
	p.ref(gitID("blob", base), copyAll(base, []byte("by id")))
	b := p.bytes(-1)
	f.Add(append([]byte{3}, b[12:len(b)-20]...))
	f.Fuzz(func(t *testing.T, data []byte) {
		lim := PackLimits{MaxObjects: 64, MaxObject: 1 << 16, MaxTotal: 1 << 20, MaxDepth: 8}
		for _, pack := range [][]byte{fixPack(data), data} {
			objs, err := ParsePack(pack, 40, lim)
			if err != nil {
				continue
			}
			var total int64
			for _, o := range objs {
				if o.ID != gitID(o.Kind, o.Data) {
					t.Fatalf("object %s is not what its id says", o.ID)
				}
				if len(o.Data) > lim.MaxObject {
					t.Fatalf("an object of %d bytes past the bound", len(o.Data))
				}
				total += int64(len(o.Data))
			}
			if total > lim.MaxTotal || len(objs) > lim.MaxObjects {
				t.Fatalf("%d objects, %d bytes past the bounds", len(objs), total)
			}
		}
	})
}
