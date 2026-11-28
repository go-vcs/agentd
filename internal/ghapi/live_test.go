package ghapi

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/go-vcs/agentd/internal/gittree"
	"github.com/go-vcs/agentd/internal/objcache"
)

// TestLiveBulk asks github.com what the bulk path needs of it: a commit-and-
// trees fetch with filter blob:none, then a fetch that wants blob ids by name.
// It runs only when AGENTD_LIVE_TOKEN_FILE names a token file (the path, never
// the token), so CI and a plain `go test` never reach the network.
func TestLiveBulk(t *testing.T) {
	tf := os.Getenv("AGENTD_LIVE_TOKEN_FILE")
	if tf == "" {
		t.Skip("AGENTD_LIVE_TOKEN_FILE not set")
	}
	tok, err := ReadToken(tf)
	if err != nil {
		t.Fatal(err)
	}
	c, err := New("https://api.github.com", tok)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetGitURL("https://github.com"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const repo, commit = "go-vcs/forge", "4804a9911cfeadbedeaf0f6be9a1a6979016958b"
	t0 := time.Now()
	objs, err := c.FetchTrees(ctx, repo, commit)
	if err != nil {
		t.Fatalf("trees: %v", err)
	}
	trees, commits := 0, 0
	var blobs []string
	for _, o := range objs {
		switch o.Kind {
		case objcache.Tree:
			trees++
			es, err := gittree.Parse(o.Data, 20)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range es {
				if e.Kind() == "blob" && len(blobs) < 40 {
					blobs = append(blobs, e.ID)
				}
			}
		case objcache.Commit:
			commits++
		default:
			t.Errorf("filter blob:none sent a %s", o.Kind)
		}
	}
	t.Logf("trees fetch: %d objects (%d commit, %d trees) in %v", len(objs), commits, trees, time.Since(t0))
	t0 = time.Now()
	got, err := c.FetchBlobs(ctx, repo, blobs)
	if err != nil {
		t.Fatalf("blobs: %v", err)
	}
	n := 0
	for _, o := range got {
		if o.Kind == objcache.Blob {
			n++
		}
	}
	t.Logf("blobs fetch: wanted %d, got %d objects (%d blobs) in %v", len(blobs), len(got), n, time.Since(t0))
	if n != len(blobs) {
		t.Fatalf("wanted %d blobs, got %d", len(blobs), n)
	}
}
