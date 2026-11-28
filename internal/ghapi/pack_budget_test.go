package ghapi

import (
	"bytes"
	"errors"
	"testing"
)

// One budget for inflated and resolved bytes, at the limits the bulk path uses
// (128 MiB), not the 64 MiB default: 200 deltas of a 1 MiB base each make 1 MiB,
// from a pack of a few KB. The refusal comes at the budget, and what was
// allocated stays near it, not at twice it.
func TestBombResolvedBytesShareTheBudgetAtBulkLimits(t *testing.T) {
	lim := bulkLimits()
	base := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	var p packWriter
	b0 := p.obj(3, base)
	for i := 0; i < 200; i++ {
		p.ofs(b0, copyAll(base, []byte{byte('a' + i%26), byte(i)}))
	}
	pack := p.bytes(-1)
	if len(pack) > 1<<20 {
		t.Fatalf("the bomb is %d bytes: not a small pack", len(pack))
	}
	underMemoryLimit(t, func() {
		if _, err := ParsePack(pack, 40, lim); !errors.Is(err, errPackBound) {
			t.Fatalf("results past the budget: %v", err)
		}
	})
}

// Inflated delta payloads count too: a pack whose payloads alone fill the
// budget leaves no room to resolve.
func TestParsePackPayloadsAndResultsShareOneBudget(t *testing.T) {
	base := bytes.Repeat([]byte("x"), 1000)
	var p packWriter
	b0 := p.obj(3, base)
	d := copyAll(base, bytes.Repeat([]byte("y"), 100))
	p.ofs(b0, d)
	lim := DefaultPackLimits()
	// 1000 (base) + len(d) (payload) + 1100 (result) is the whole of it.
	lim.MaxTotal = int64(1000 + len(d) + 1100)
	if _, err := ParsePack(p.bytes(-1), 40, lim); err != nil {
		t.Fatalf("exactly the budget: %v", err)
	}
	lim.MaxTotal--
	if _, err := ParsePack(p.bytes(-1), 40, lim); !errors.Is(err, errPackBound) {
		t.Fatalf("one byte over the budget: %v", err)
	}
}
