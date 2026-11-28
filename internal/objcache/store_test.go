package objcache

import (
	"errors"
	"testing"
)

// Store verifies like Admit and writes the disk tier; Known sees both tiers
// without counting.
func TestStoreKeepsVerifiedObjectsInBothTiers(t *testing.T) {
	d, _ := openDisk(t, nil)
	data := []byte("a blob that came in a pack\n")
	id := idOf(t, Blob, data)
	c := New(Limits{Disk: d})

	if c.Known(id) {
		t.Fatal("known before it was stored")
	}
	if err := c.Store(id, Blob, []byte("not the content")); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a lie was stored: %v", err)
	}
	if c.Known(id) {
		t.Fatal("a refused object is known")
	}
	if _, _, ok := d.Get(id); ok {
		t.Fatal("a refused object reached the disk")
	}
	if err := c.Store(id, Blob, data); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := d.Get(id); !ok {
		t.Fatal("Store did not write the disk tier")
	}
}

func TestKnownSeesMemoryAndDiskWithoutCounting(t *testing.T) {
	d, _ := openDisk(t, nil)
	data := []byte("only on disk\n")
	id := idOf(t, Blob, data)
	if err := d.Put(id, Blob, data); err != nil {
		t.Fatal(err)
	}
	c := New(Limits{Disk: d})
	if !c.Known(id) {
		t.Fatal("the disk tier is not seen")
	}
	mem := New(Limits{})
	if mem.Known(id) {
		t.Fatal("known with no tier holding it")
	}
	if err := mem.Store(id, Blob, data); err != nil {
		t.Fatal(err)
	}
	if !mem.Known(id) {
		t.Fatal("memory tier not seen")
	}
	if s := mem.Stats(); s.Hits != 0 || s.Misses != 0 {
		t.Fatalf("Known counted: %+v", s)
	}
}
