package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-vcs/agentd/internal/aerr"
	"github.com/go-vcs/agentd/internal/objcache"
	"github.com/go-vcs/agentd/internal/verdict"
	"github.com/go-vcs/agentd/internal/wire"
)

// bulkBE adds the bulk path to the object fake, counting its requests and able
// to fail or lie.
type bulkBE struct {
	*objBE
	trees, blobs         atomic.Int64
	failTrees, failBlobs bool
	lieBlobs             bool // the right id with other content
	extra                bool // objects nobody asked for
	extraTree            bool // a valid tree no path reaches
}

func (b *bulkBE) FetchTrees(_ context.Context, _, commit string) ([]objcache.Object, error) {
	b.trees.Add(1)
	if b.failTrees {
		return nil, aerr.New(aerr.Unavailable, "no bulk today")
	}
	out := []objcache.Object{}
	for k, d := range b.objects {
		kind, id, _ := strings.Cut(k, ":")
		if kind == objcache.Tree || id == commit {
			out = append(out, objcache.Object{ID: id, Kind: kind, Data: d})
		}
	}
	if b.extraTree {
		id, _ := objcache.ID(len(commit), objcache.Tree, nil)
		out = append(out, objcache.Object{ID: id, Kind: objcache.Tree, Data: nil})
	}
	return out, nil
}

func (b *bulkBE) FetchBlobs(_ context.Context, _ string, ids []string) ([]objcache.Object, error) {
	b.blobs.Add(1)
	if b.failBlobs {
		return nil, errors.New("upstream said no")
	}
	var out []objcache.Object
	for _, id := range ids {
		d, ok := b.objects[objcache.Blob+":"+id]
		if !ok {
			continue
		}
		if b.lieBlobs {
			d = append([]byte("tampered "), d...)
		}
		out = append(out, objcache.Object{ID: id, Kind: objcache.Blob, Data: d})
	}
	if b.extra {
		out = append(out, objcache.Object{ID: strings.Repeat("ab", 20), Kind: objcache.Blob, Data: []byte("nobody asked")})
	}
	return out, nil
}

func bulkSrv(t *testing.T, n int, mod func(*bulkBE)) (*bulkBE, string, func(string) (int, []byte), string, *Server) {
	t.Helper()
	be := &bulkBE{objBE: &objBE{fakeBE: fakeBE{state: verdict.Green}}}
	commit, _ := manyFiles(t, be.objBE, n)
	if mod != nil {
		mod(be)
	}
	root := t.TempDir()
	ts, srv := start(t, be, func(l *Limits) { l.MaterializeRoot = root })
	sess := hello(t, ts, "a")
	return be, commit, func(dir string) (int, []byte) {
		return post(t, ts, "/v1/materialize", wire.MaterializeReq{Session: sess, Repo: "o/r", Commit: commit, Dir: dir})
	}, root, srv
}

func okMat(t *testing.T, do func(string) (int, []byte), dir string, files int) {
	t.Helper()
	code, body := do(dir)
	var r wire.MaterializeReply
	if code != 200 || json.Unmarshal(body, &r) != nil || r.Files != files {
		t.Fatalf("%d %s", code, body)
	}
}

func TestBulkColdMaterializeIsTwoRequests(t *testing.T) {
	be, _, do, root, _ := bulkSrv(t, 40, nil)
	okMat(t, do, "w", 40)
	if be.trees.Load() != 1 || be.blobs.Load() != 1 || be.fetches.Load() != 0 {
		t.Fatalf("%d tree, %d blob bulk requests and %d per-object fetches, want 1, 1, 0", be.trees.Load(), be.blobs.Load(), be.fetches.Load())
	}
	if b, err := os.ReadFile(filepath.Join(root, "w", "f039")); err != nil || string(b) != "file 39\n" {
		t.Fatalf("%q %v", b, err)
	}
	// warm: nothing is asked of the upstream at all
	okMat(t, do, "w2", 40)
	if be.trees.Load() != 1 || be.blobs.Load() != 1 || be.fetches.Load() != 0 {
		t.Fatalf("a warm materialize asked again: %d %d %d", be.trees.Load(), be.blobs.Load(), be.fetches.Load())
	}
}

func TestBulkBlobsAreAskedInChunks(t *testing.T) {
	be, _, do, _, _ := bulkSrv(t, 300, nil)
	okMat(t, do, "w", 300)
	if be.blobs.Load() != 2 || be.fetches.Load() != 0 { // 256 + 44
		t.Fatalf("%d blob requests, %d per-object fetches", be.blobs.Load(), be.fetches.Load())
	}
}

func TestBulkFailureFallsBackToPerObject(t *testing.T) {
	for name, mod := range map[string]func(*bulkBE){
		"trees": func(b *bulkBE) { b.failTrees = true },
		"blobs": func(b *bulkBE) { b.failBlobs = true },
		"both":  func(b *bulkBE) { b.failTrees, b.failBlobs = true, true },
	} {
		be, _, do, root, _ := bulkSrv(t, 20, mod)
		okMat(t, do, "w", 20)
		if be.fetches.Load() == 0 {
			t.Errorf("%s: nothing was fetched one by one", name)
		}
		if b, err := os.ReadFile(filepath.Join(root, "w", "f019")); err != nil || string(b) != "file 19\n" {
			t.Errorf("%s: %q %v", name, b, err)
		}
	}
}

// What the bulk path returns is verified like everything else: a blob that does
// not hash to its id is not kept, and the per-object path supplies the truth.
func TestBulkLiesAreNeverKept(t *testing.T) {
	be, _, do, root, srv := bulkSrv(t, 10, func(b *bulkBE) { b.lieBlobs = true })
	okMat(t, do, "w", 10)
	if b, err := os.ReadFile(filepath.Join(root, "w", "f003")); err != nil || string(b) != "file 3\n" {
		t.Fatalf("%q %v", b, err)
	}
	if srv.Cache().Stats().Refused < 10 || be.fetches.Load() < 10 {
		t.Fatalf("refused %d, fetched %d one by one", srv.Cache().Stats().Refused, be.fetches.Load())
	}
}

func TestBulkIgnoresObjectsNobodyAskedFor(t *testing.T) {
	_, _, do, _, srv := bulkSrv(t, 5, func(b *bulkBE) { b.extra = true })
	okMat(t, do, "w", 5)
	if srv.Cache().Known(strings.Repeat("ab", 20)) {
		t.Fatal("an unrequested object was kept")
	}
}

// A tree the commit does not reach is not kept, however valid its id.
func TestBulkKeepsOnlyTreesReachableFromTheCommit(t *testing.T) {
	_, commit, do, _, srv := bulkSrv(t, 5, func(b *bulkBE) { b.extraTree = true })
	okMat(t, do, "w", 5)
	empty, _ := objcache.ID(len(commit), objcache.Tree, nil)
	if srv.Cache().Known(empty) {
		t.Fatal("an unreachable tree was kept")
	}
}

func TestOnPaths(t *testing.T) {
	paths := []string{"cmd/x", "proto/", "go.mod"}
	for p, want := range map[string]bool{
		"cmd": true, "cmd/x": true, "cmd/x/y": true, "cmd/y": false,
		"proto": true, "proto/a/b": true, "docs": false, "go.mod": true, "cmdx": false,
	} {
		if got := onPaths(p, paths); got != want {
			t.Errorf("%q: %v, want %v", p, got, want)
		}
	}
	if !onPaths("anything", nil) {
		t.Error("no paths means all")
	}
}

// After one bulk failure the rest of the Materialize does not ask the bulk path
// again: no failing request is paid per chunk.
func TestBulkCircuitBreaker(t *testing.T) {
	be, _, do, _, _ := bulkSrv(t, 300, func(b *bulkBE) { b.failTrees = true })
	okMat(t, do, "w", 300)
	if be.trees.Load() != 1 || be.blobs.Load() != 0 {
		t.Fatalf("trees failed: %d tree and %d blob bulk requests, want 1 and 0", be.trees.Load(), be.blobs.Load())
	}
	be, _, do, _, _ = bulkSrv(t, 600, func(b *bulkBE) { b.failBlobs = true })
	okMat(t, do, "w", 600)
	if be.blobs.Load() != 1 {
		t.Fatalf("blobs failed: %d bulk blob requests, want 1 (of 3 chunks)", be.blobs.Load())
	}
}
