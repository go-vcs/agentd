package daemon

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-vcs/agentd/internal/aerr"
	"github.com/go-vcs/agentd/internal/ghapi"
	"github.com/go-vcs/agentd/internal/gittree"
	"github.com/go-vcs/agentd/internal/materialize"
	"github.com/go-vcs/agentd/internal/objcache"
	"github.com/go-vcs/agentd/internal/wire"
)

// fetcher adapts the verified object path to materialize.Fetcher: every tree
// and blob a checkout writes has had its id recomputed.
type fetcher struct {
	s    *Server
	repo string
	// bulkDown is set, for the rest of one Materialize, by the first bulk request
	// that fails: the remaining objects go straight to the per-object path rather
	// than each chunk paying a failing request first.
	bulkDown *atomic.Bool
}

func (f fetcher) bulkOn() bool { return f.s.bulk != nil && !f.bulkDown.Load() }

func (f fetcher) Tree(ctx context.Context, id string) ([]gittree.Entry, error) {
	es, _, err := f.s.tree(ctx, f.repo, id)
	return es, err
}

func (f fetcher) Blob(ctx context.Context, id string) ([]byte, error) {
	d, _, err := f.s.object(ctx, f.repo, objcache.Blob, id)
	return d, err
}

// BulkBackend is the optional half of a Backend that serves many objects per
// request (two protocol v2 fetches instead of one request per tree and blob).
// What it returns is NOT trusted: every object goes through the cache's Store,
// which recomputes the id, and a failure only means the per-object path runs.
type BulkBackend interface {
	// FetchTrees returns the commit and all the trees reachable from it.
	FetchTrees(ctx context.Context, repo, commit string) ([]objcache.Object, error)
	// FetchBlobs returns the blobs ids (at most ghapi.MaxBulkWants).
	FetchBlobs(ctx context.Context, repo string, ids []string) ([]objcache.Object, error)
}

// bulkTrees brings the commit and every tree of it into the cache with one
// upstream request, unless the commit is already known (memory or disk): then
// the walk will find its trees as well. Best effort: an error, a pack the cache
// refuses, or trees evicted before the walk reaches them, cost the per-object
// requests the walk makes anyway.
//
// Only what the checkout will read is kept: the commit, its root tree and the
// trees reached from it along paths (all of them when paths is empty). A server
// that adds trees nobody asked for cannot fill the cache with them.
func (s *Server) bulkTrees(ctx context.Context, repo, commit string, paths []string) (failed bool) {
	if s.bulk == nil || s.cache.Known(commit) {
		return false
	}
	objs, err := s.bulk.FetchTrees(ctx, repo, commit)
	if err != nil {
		return true // the per-object path follows, and the blobs skip the bulk path too
	}
	byID := make(map[string]objcache.Object, len(objs))
	for _, o := range objs {
		if o.Kind == objcache.Tree || o.Kind == objcache.Commit && o.ID == commit {
			byID[o.ID] = o
		}
	}
	// A commit that is missing, or whose first header is not a tree, leaves root
	// empty: Store refuses what is not the commit, and no tree is named "", so the
	// walk below stores nothing (doMaterialize reads the commit and refuses it).
	c := byID[commit]
	root, _ := commitTree(c.Data, len(commit))
	if s.cache.Store(c.ID, c.Kind, c.Data) != nil {
		return
	}
	type item struct{ id, path string }
	queue := []item{{root, ""}}
	seen := map[string]bool{root: true}
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		o, ok := byID[it.id]
		if !ok || s.cache.Store(o.ID, o.Kind, o.Data) != nil {
			continue
		}
		es, err := gittree.Parse(o.Data, len(commit)/2)
		if err != nil {
			continue
		}
		for _, e := range es {
			p := e.Name
			if it.path != "" {
				p = it.path + "/" + e.Name
			}
			if e.Kind() == objcache.Tree && !seen[e.ID] && onPaths(p, paths) {
				seen[e.ID] = true
				queue = append(queue, item{e.ID, p})
			}
		}
	}
	return false
}

// onPaths reports whether the tree at path p can matter to a checkout of paths:
// it is one of them, under one, or on the way to one. No paths means all.
func onPaths(p string, paths []string) bool {
	if len(paths) == 0 {
		return true
	}
	for _, q := range paths {
		q = strings.Trim(q, "/")
		if p == q || strings.HasPrefix(p, q+"/") || strings.HasPrefix(q, p+"/") {
			return true
		}
	}
	return false
}

// bulkBlobs fetches the blobs of ids that are not known yet, MaxBulkWants at a
// time, and returns the ids that are still missing afterwards.
func (s *Server) bulkBlobs(ctx context.Context, repo string, ids []string, down *atomic.Bool) []string {
	want := make(map[string]bool, len(ids))
	var missing []string
	for _, id := range ids {
		if !want[id] && !s.cache.Known(id) {
			want[id] = true
			missing = append(missing, id)
		}
	}
	for i := 0; i < len(missing); i += ghapi.MaxBulkWants {
		part := missing[i:min(i+ghapi.MaxBulkWants, len(missing))]
		objs, err := s.bulk.FetchBlobs(ctx, repo, part)
		if err != nil {
			down.Store(true)
			break
		}
		for _, o := range objs {
			if o.Kind == objcache.Blob && want[o.ID] {
				_ = s.cache.Store(o.ID, o.Kind, o.Data)
			}
		}
	}
	rest := missing[:0:0]
	for _, id := range missing {
		if !s.cache.Known(id) {
			rest = append(rest, id)
		}
	}
	return rest
}

// PrefetchChunk is how many blobs one bulk request is asked for.
func (f fetcher) PrefetchChunk() int {
	if f.bulkOn() {
		return ghapi.MaxBulkWants
	}
	return materialize.PrefetchChunk
}

// MaxFetchWorkers caps Limits.FetchWorkers, so a misconfiguration cannot turn
// one checkout into a flood the forge answers with its secondary rate limit.
const MaxFetchWorkers = 32

// Prefetch is the bulk path: it fetches the blobs concurrently, at most
// FetchWorkers at a time, into the verified cache, so the sequential writer
// finds them there. Every object still goes through Server.object, so each is
// recomputed against its id once, and one id is fetched once however many
// workers want it. The first error stops the rest.
func (f fetcher) Prefetch(ctx context.Context, ids []string) error {
	if f.bulkOn() {
		// One request for the lot; only what it did not bring goes one by one
		// (nothing: the pool below has nothing to do).
		ids = f.s.bulkBlobs(ctx, f.repo, ids, f.bulkDown)
	}
	n := f.s.lim.FetchWorkers
	if n < 1 {
		n = 1
	}
	if n > MaxFetchWorkers {
		n = MaxFetchWorkers
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg    sync.WaitGroup
		once  sync.Once
		first error
	)
	next := make(chan string)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range next {
				if _, _, err := f.s.object(ctx, f.repo, objcache.Blob, id); err != nil {
					once.Do(func() { first = err; cancel() })
				}
			}
		}()
	}
feed:
	for _, id := range ids {
		select {
		case next <- id:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}

// commitTree returns the tree id a verified commit names. The commit is
// refused unless its first header is "tree <id>" with an id of the commit's
// own length.
func commitTree(raw []byte, idLen int) (string, error) {
	p := []byte("tree ")
	if !bytes.HasPrefix(raw, p) || len(raw) < len(p)+idLen+1 || raw[len(p)+idLen] != '\n' {
		return "", aerr.New(aerr.ObjectMismatch, "the commit object does not start with its tree header")
	}
	id := string(raw[len(p) : len(p)+idLen])
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", aerr.New(aerr.ObjectMismatch, "the commit object names a malformed tree id")
		}
	}
	return id, nil
}

func (s *Server) materialize(w http.ResponseWriter, r *http.Request) {
	var req wire.MaterializeReq
	if err := wire.Decode(r.Body, s.lim.MaxBody, &req); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.session(req.Session); err != nil {
		s.fail(w, err)
		return
	}
	if s.lim.MaterializeRoot == "" {
		s.fail(w, aerr.New(aerr.NotPermitted, "this daemon was started without a materialize root"))
		return
	}
	if err := target(req.Repo, req.Commit); err != nil {
		s.fail(w, err)
		return
	}
	if s.mats.Add(1) > int64(s.lim.MaterializeMax) {
		s.mats.Add(-1)
		s.fail(w, aerr.New(aerr.RateLimited, "too many materializations running").RetryAfter(time.Second))
		return
	}
	defer s.mats.Add(-1)
	ctx, cancel := context.WithTimeout(r.Context(), s.lim.MaterializeTime)
	defer cancel()
	res, err := s.doMaterialize(ctx, req)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.ok(w, res)
}

func (s *Server) doMaterialize(ctx context.Context, req wire.MaterializeReq) (wire.MaterializeReply, error) {
	down := new(atomic.Bool)
	down.Store(s.bulkTrees(ctx, req.Repo, req.Commit, req.Paths))
	raw, _, err := s.object(ctx, req.Repo, objcache.Commit, req.Commit)
	if err != nil {
		return wire.MaterializeReply{}, err
	}
	tree, err := commitTree(raw, len(req.Commit))
	if err != nil {
		return wire.MaterializeReply{}, err
	}
	root, err := os.OpenRoot(s.lim.MaterializeRoot)
	if err != nil {
		return wire.MaterializeReply{}, err // INTERNAL: the path stays in the daemon
	}
	defer root.Close()
	res, err := materialize.Write(ctx, root, req.Dir, tree, req.Paths, fetcher{s, req.Repo, down}, s.lim.Materialize)
	if err != nil {
		return wire.MaterializeReply{}, err
	}
	return wire.MaterializeReply{
		Commit: req.Commit, Tree: tree, Dir: filepath.Join(s.lim.MaterializeRoot, filepath.FromSlash(req.Dir)),
		Files: res.Files, Bytes: res.Bytes,
	}, nil
}
