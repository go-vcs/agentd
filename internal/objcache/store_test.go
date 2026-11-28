package objcache

import (
	"errors"
	"os"
	"path/filepath"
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

// Has is an index and a stat: it does not read the object, count, or reorder,
// and a file that is gone or of the wrong size is not "had".
func TestDiskHasDoesNotReadOrCount(t *testing.T) {
	d, dir := openDisk(t, nil)
	data := []byte("held on disk\n")
	id := idOf(t, Blob, data)
	if d.Has(id) || d.Has("not an id") {
		t.Fatal("had what was never put")
	}
	if err := d.Put(id, Blob, data); err != nil {
		t.Fatal(err)
	}
	before := d.Stats()
	if !d.Has(id) {
		t.Fatal("not had after Put")
	}
	if after := d.Stats(); after != before {
		t.Fatalf("Has counted: %+v -> %+v", before, after)
	}
	p := filepath.Join(dir, relPath(id))
	if err := os.WriteFile(p, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if d.Has(id) {
		t.Fatal("a file of another size is had")
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if d.Has(id) {
		t.Fatal("a missing file is had")
	}
}

// A file nobody indexed is not "had", whatever it holds.
func TestDiskHasIgnoresAFileTheIndexDoesNotHold(t *testing.T) {
	d, dir := openDisk(t, nil)
	data := []byte("planted\n")
	id := idOf(t, Blob, data)
	p := filepath.Join(dir, relPath(id))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil { // empty: the size of an absent index entry
		t.Fatal(err)
	}
	if d.Has(id) {
		t.Fatal("an unindexed file is had")
	}
}
