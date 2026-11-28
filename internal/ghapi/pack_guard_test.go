package ghapi

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/go-vcs/agentd/internal/aerr"
)

// resum gives a pack the trailer its (edited) bytes hash to.
func resum(b []byte) []byte {
	body := b[:len(b)-20]
	sum := sha1.Sum(body)
	return append(append([]byte{}, body...), sum[:]...)
}

func TestParsePackHeaderGuards(t *testing.T) {
	var p packWriter
	empty := p.bytes(-1)
	if _, err := ParsePack(empty, 40, DefaultPackLimits()); err != nil {
		t.Fatalf("an empty pack: %v", err)
	}
	for _, n := range []int{7, 41, 0} {
		if _, err := ParsePack(empty, n, DefaultPackLimits()); !errors.Is(err, errPackBad) {
			t.Errorf("id length %d: %v", n, err)
		}
	}
	for v, ok := range map[byte]bool{1: false, 2: true, 3: true, 4: false} {
		b := append([]byte{}, empty...)
		b[7] = v
		_, err := ParsePack(resum(b), 40, DefaultPackLimits())
		if (err == nil) != ok {
			t.Errorf("version %d: %v", v, err)
		}
	}
	b := append([]byte{}, empty...)
	b[0] = 'X'
	if _, err := ParsePack(resum(b), 40, DefaultPackLimits()); !errors.Is(err, errPackBad) {
		t.Errorf("magic: %v", err)
	}
}

// The declared sizes are summed and bounded before anything is inflated: the
// second entry here is garbage that would be refused as bad if it were read.
func TestParsePackDeclaredTotalIsBoundedBeforeInflating(t *testing.T) {
	lim := DefaultPackLimits()
	lim.MaxTotal = 10
	var p packWriter
	p.obj(3, []byte("12345678"))
	p.b.Write(entryHdr(3, 8))
	p.b.Write([]byte{1, 2, 3})
	p.count++
	if _, err := ParsePack(p.bytes(-1), 40, lim); !errors.Is(err, errPackBound) {
		t.Errorf("%v", err)
	}
}

func TestParsePackInflateLies(t *testing.T) {
	data := []byte("12345678")
	raw := func(declared int, stream []byte) []byte {
		var p packWriter
		p.b.Write(entryHdr(3, declared))
		p.b.Write(stream)
		p.count++
		return p.bytes(-1)
	}
	badSum := zl(data)
	badSum[len(badSum)-1] ^= 1
	for name, pack := range map[string][]byte{
		"declared larger than the stream":  raw(9, zl(data)),
		"declared smaller than the stream": raw(3, zl(data)),
		"checksum of the stream is wrong":  raw(8, badSum),
		"stream cut short":                 raw(8, zl(data)[:len(zl(data))-3]),
	} {
		if _, err := ParsePack(pack, 40, DefaultPackLimits()); !errors.Is(err, errPackBad) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A delta that points outside the pack is refused where it is read, not after
// the entries behind it: the entry behind it here is over the object bound.
func TestParsePackBadOfsDeltaIsRefusedWhereItIsRead(t *testing.T) {
	d := copyAll([]byte("base"), []byte("x"))
	for name, off := range map[string][]byte{
		"offset 0":            {0},
		"before the pack":     ofsEnc(100000),
		"offset of the entry": ofsEnc(0),
	} {
		var p packWriter
		p.obj(3, []byte("base"))
		p.b.Write(entryHdr(packOfsDelta, len(d)))
		p.b.Write(off)
		p.b.Write(zl(d))
		p.count++
		p.b.Write(entryHdr(3, 3<<20)) // over MaxObject
		p.count++
		if _, err := ParsePack(p.bytes(-1), 40, DefaultPackLimits()); !errors.Is(err, errPackBad) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestApplyDeltaRefusals(t *testing.T) {
	base := []byte("0123456789")
	sz := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	withCap := func(b []byte) []byte { return append(make([]byte, 0, 256), b...) }
	for name, d := range map[string][]byte{
		"empty":                     {},
		"base size cut":             {0x8a},
		"result size cut":           sz(sizeVar(10), []byte{0x80}),
		"result size of six bytes":  sz(sizeVar(10), []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x00}),
		"base size of six bytes":    {0x8a, 0x80, 0x80, 0x80, 0x80, 0x00},
		"copy without its offset":   sz(sizeVar(10), sizeVar(1), []byte{0x81}),
		"copy without its size":     sz(sizeVar(10), sizeVar(1), []byte{0x90}),
		"insert past the delta":     withCap(sz(sizeVar(10), sizeVar(5), []byte{5, 'a', 'b'})),
		"insert past the result":    withCap(sz(sizeVar(10), sizeVar(1), []byte{3, 'a', 'b', 'c'})),
		"copy past the result size": sz(sizeVar(10), sizeVar(1), []byte{0x90, 5}),
	} {
		if _, err := applyDelta(base, d, 1<<20, 1<<20); !errors.Is(err, errPackBad) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// and the values just inside the guards are accepted
	got, err := applyDelta(base, sz(sizeVar(10), sizeVar(3), []byte{0x91, 2, 3}), 1<<20, 1<<20)
	if err != nil || string(got) != "234" {
		t.Errorf("%q %v", got, err)
	}
	got, err = applyDelta(base, sz(sizeVar(10), sizeVar(2), []byte{2, 'a', 'b'}), 1<<20, 1<<20)
	if err != nil || string(got) != "ab" {
		t.Errorf("%q %v", got, err)
	}
}

func TestBulkFormatAndBackendGuards(t *testing.T) {
	var body []byte
	var req http.Request
	c := gitServer(t, 200, nil, &req, &body)
	id64 := strings.Repeat("a", 64)
	_, _ = c.FetchTrees(context.Background(), "o/r", id64)
	if !bytes.Contains(body, []byte("object-format=sha256")) {
		t.Errorf("a 64-digit commit must ask for sha256: %q", body)
	}
	_, _ = c.FetchBlobs(context.Background(), "o/r", []string{id64})
	if !bytes.Contains(body, []byte("object-format=sha256")) {
		t.Errorf("64-digit blobs must ask for sha256: %q", body)
	}
	nogit, _ := New("http://127.0.0.1:1", "tok")
	if _, err := nogit.FetchBlobs(context.Background(), "o/r", []string{strings.Repeat("a", 40)}); aerr.As(err).Reason != aerr.UnsupportedBackend {
		t.Errorf("no git endpoint: %v", err)
	}
}
