package ghapi

import (
	"bytes"
	"testing"
)

// refApply is a second, plain reading of a delta (gitformat-pack, "Deltified
// representation"), used as the oracle of FuzzApplyDelta: it must agree with
// applyDelta on every input whose result fits the bounds.
func refApply(base, delta []byte) ([]byte, bool) {
	rd := func(i int) (int, int, bool) {
		v, s := 0, 0
		for ; i < len(delta) && s <= 28; s += 7 {
			c := delta[i]
			i++
			v |= int(c&0x7f) << s
			if c&0x80 == 0 {
				return v, i, true
			}
		}
		return 0, i, false
	}
	bs, i, ok := rd(0)
	if !ok || bs != len(base) {
		return nil, false
	}
	rs, i, ok := rd(i)
	if !ok {
		return nil, false
	}
	var out []byte
	for i < len(delta) {
		op := int(delta[i])
		i++
		switch {
		case op == 0:
			return nil, false
		case op&0x80 == 0:
			if i+op > len(delta) {
				return nil, false
			}
			out = append(out, delta[i:i+op]...)
			i += op
		default:
			off, n := 0, 0
			for b := 0; b < 7; b++ {
				if op&(1<<b) == 0 {
					continue
				}
				if i >= len(delta) {
					return nil, false
				}
				if b < 4 {
					off |= int(delta[i]) << (8 * b)
				} else {
					n |= int(delta[i]) << (8 * (b - 4))
				}
				i++
			}
			if n == 0 {
				n = 0x10000
			}
			if off+n > len(base) {
				return nil, false
			}
			out = append(out, base[off:off+n]...)
		}
		if len(out) > rs {
			return nil, false
		}
	}
	return out, len(out) == rs
}

func FuzzApplyDelta(f *testing.F) {
	base := []byte("the base object, long enough to copy from\n")
	f.Add(base, copyAll(base, []byte("tail")))
	f.Add(base, []byte{byte(len(base)), 5, 0x91, 4, 5, 'x'})                                       // a copy at offset 4 (flags 0x01), size 5 (0x10)
	f.Add(base, []byte{byte(len(base)), 0})                                                        // empty result
	f.Add(base, []byte{byte(len(base)), 1, 0})                                                     // opcode 0
	f.Add(base, []byte{byte(len(base) + 1), 0})                                                    // wrong base size
	f.Add(base, []byte{byte(len(base)), 200, 1})                                                   // result past the bound, short instructions
	f.Add(base, []byte{byte(len(base)), 3, 0x90})                                                  // copy size byte missing
	f.Add(base, []byte{byte(len(base)), 3, 0x81})                                                  // copy offset byte missing
	f.Add(base, []byte{byte(len(base)), 3, 5, 'a'})                                                // insert past the end
	f.Add(base, []byte{byte(len(base)), 0x80, 0x80, 0x08})                                         // a result of 128 KiB: past maxResult
	f.Add(base, []byte{byte(len(base)), 1, 0x80})                                                  // size 0 means 0x10000, past the base
	f.Add(base, []byte{byte(len(base)), 1, 0x91, 40, 5})                                           // copy past the base end
	f.Add(base, []byte{byte(len(base)), 2, 2, 'a', 'b', 'c'})                                      // more than declared
	f.Add(base, []byte{byte(len(base)), 3, 0x91, 0, 5, 'a'})                                       // fewer than declared
	f.Add(bytes.Repeat([]byte("z"), 0x10000), []byte{0x80, 0x80, 0x04, 0x80})                      // copy of 0x10000 bytes
	f.Add(bytes.Repeat([]byte("z"), 0x10000), []byte{0x80, 0x80, 0x04, 0x81, 1})                   // 0x10000 from offset 1: past the base
	f.Add(base, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0x7f, 0})                                     // size varint too long
	f.Add(base, append([]byte{byte(len(base)), 0x80, 0x01}, bytes.Repeat([]byte{1, 'q'}, 128)...)) // many inserts
	f.Fuzz(func(t *testing.T, base, delta []byte) {
		const maxResult, room = 1 << 16, 1 << 17
		got, err := applyDelta(base, delta, maxResult, room)
		want, ok := refApply(base, delta)
		if err != nil {
			// A refusal must be right: either the oracle refuses too, or the result is
			// legitimately past the bound.
			if ok && len(want) <= maxResult {
				t.Fatalf("refused (%v) a delta the oracle applies to %d bytes", err, len(want))
			}
			return
		}
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("applied to %d bytes, the oracle says %d bytes, ok=%v", len(got), len(want), ok)
		}
		if len(got) > maxResult {
			t.Fatalf("%d bytes past the bound", len(got))
		}
	})
}

// FuzzParsePackStructured builds a valid pack around fuzzed delta payloads, so
// every entry is a proper zlib stream and the fuzzer's bytes reach applyDelta
// and resolve (FuzzParsePack's mutations die at the Adler-32 of the stream).
// mode picks how the first delta names its base, chain adds that many deltas
// each on the one before, to meet the depth bound.
func FuzzParsePackStructured(f *testing.F) {
	base := []byte("the base object\n")
	f.Add(base, copyAll(base, []byte("tail")), copyAll(base, []byte("more")), byte(0), byte(0))
	f.Add(base, copyAll(base, []byte("tail")), []byte{}, byte(1), byte(2))
	f.Add(base, copyAll(base, []byte("tail")), []byte{}, byte(2), byte(0)) // a base not in the pack
	f.Add(base, copyAll(base, []byte("tail")), copyAll(append(append([]byte{}, base...), "tail"...), []byte("x")), byte(3), byte(0))
	f.Add(base, copyAll(base, []byte("tail")), []byte{}, byte(0), byte(5)) // a chain past the depth bound
	f.Add(base, []byte{byte(len(base)), 3, 1, 'a'}, []byte{}, byte(1), byte(1))
	f.Fuzz(func(t *testing.T, base, d1, d2 []byte, mode, chain byte) {
		var p packWriter
		b0 := p.obj(3, base)
		switch mode % 4 {
		case 0:
			p.ofs(b0, d1)
		case 1:
			p.ref(gitID("blob", base), d1)
		case 2:
			p.ref("0123456789abcdef0123456789abcdef01234567", d1)
		case 3:
			p.ofs(p.ofs(b0, d1), d2)
		}
		prev, data := b0, append([]byte(nil), base...)
		for i := 0; i < int(chain)%7; i++ {
			prev = p.ofs(prev, copyAll(data, []byte("x")))
			data = append(data, 'x')
		}
		lim := PackLimits{MaxObjects: 64, MaxObject: 1 << 16, MaxTotal: 1 << 20, MaxDepth: 3}
		objs, err := ParsePack(p.bytes(-1), 40, lim)
		if err != nil {
			return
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
		if len(objs) != int(p.count) || total > lim.MaxTotal {
			t.Fatalf("%d objects of %d, %d bytes", len(objs), p.count, total)
		}
	})
}
