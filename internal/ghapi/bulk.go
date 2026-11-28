package ghapi

import (
	"bytes"
	"context"
	"errors"
	"strconv"

	"github.com/go-vcs/agentd/internal/aerr"
	"github.com/go-vcs/agentd/internal/objcache"
	"github.com/go-vcs/gitproto/pktline"
)

// The bulk path, two protocol v2 fetches instead of one REST request per tree
// and per blob (gitprotocol-v2 "fetch", the way a partial clone works,
// partial-clone):
//
//	want <commit>, deepen 1, filter blob:none, done   the commit and every tree of it
//	want <blob>... , done                             the blobs the checkout needs
//
// Nothing here is trusted: ParsePack bounds the pack and recomputes every id,
// and the caller's cache admits an object only under the id its content has. A
// want the server refuses, or a pack past a bound, is an error the caller
// answers by falling back to the per-object path.

const (
	// maxTreesWire bounds the answer of the commit-and-trees fetch. A repository
	// whose trees do not fit is read object by object instead.
	maxTreesWire = 16 << 20
	// maxBlobsWire bounds one blobs fetch: the blobs of a chunk (each up to
	// MaxObject, deltified or not) and the pack framing.
	maxBlobsWire = 64 << 20

	// MaxBulkWants is how many ids one blobs fetch may ask for.
	MaxBulkWants = 256
)

func bulkRequest(format string, filter bool, deepen bool, wants []string) []byte {
	var b bytes.Buffer
	w := pktline.NewWriter(&b)
	// A pkt-line holding a short ASCII line cannot fail to be written to a Buffer.
	_ = w.Text("command=fetch")
	_ = w.Text("agent=forge-agentd")
	_ = w.Text("object-format=" + format)
	_ = w.Delim()
	_ = w.Text("no-progress")
	_ = w.Text("ofs-delta")
	if filter {
		_ = w.Text("filter blob:none")
	}
	for _, id := range wants {
		_ = w.Text("want " + id)
	}
	if deepen {
		_ = w.Text("deepen 1")
	}
	_ = w.Text("done")
	_ = w.Flush()
	return b.Bytes()
}

func formatOf(id string) string {
	if len(id) == 64 {
		return "sha256"
	}
	return "sha1"
}

// bulkLimits are the pack bounds of one bulk answer.
func bulkLimits() PackLimits {
	l := DefaultPackLimits()
	l.MaxTotal = 128 << 20
	return l
}

// FetchTrees returns the commit and every tree reachable from it, in one fetch.
func (c *Client) FetchTrees(ctx context.Context, repo, commit string) ([]objcache.Object, error) {
	if c.git == nil {
		return nil, aerr.New(aerr.UnsupportedBackend, "no git endpoint")
	}
	if !ValidRepo(repo) || !hexID(commit) {
		return nil, aerr.New(aerr.Malformed, "repo must be owner/name and commit a full id")
	}
	return c.bulk(ctx, repo, bulkRequest(formatOf(commit), true, true, []string{commit}), len(commit), maxTreesWire)
}

// FetchBlobs returns the blobs ids, in one fetch. The ids are asked for by name,
// not by reachability: the server must allow wanting any object (GitHub does).
func (c *Client) FetchBlobs(ctx context.Context, repo string, ids []string) ([]objcache.Object, error) {
	if c.git == nil {
		return nil, aerr.New(aerr.UnsupportedBackend, "no git endpoint")
	}
	if !ValidRepo(repo) || len(ids) == 0 || len(ids) > MaxBulkWants {
		return nil, aerr.New(aerr.Malformed, "repo must be owner/name and 1 to "+strconv.Itoa(MaxBulkWants)+" ids")
	}
	for _, id := range ids {
		if !hexID(id) || len(id) != len(ids[0]) {
			return nil, aerr.New(aerr.Malformed, "ids must be full ids of one length")
		}
	}
	return c.bulk(ctx, repo, bulkRequest(formatOf(ids[0]), false, false, ids), len(ids[0]), maxBlobsWire)
}

func (c *Client) bulk(ctx context.Context, repo string, req []byte, idLen, wire int) ([]objcache.Object, error) {
	pack, err := c.uploadPack(ctx, repo, req, wire)
	switch {
	case err == nil:
	case errors.Is(err, errNotOurRef):
		return nil, aerr.New(aerr.NotFound, "object not found")
	case errors.Is(err, errWire):
		return nil, aerr.New(aerr.BoundExceeded, "upstream answer larger than "+strconv.Itoa(wire)+" bytes")
	case errors.Is(err, errPack):
		return nil, aerr.New(aerr.Unavailable, "upstream answer unreadable")
	default:
		return nil, err
	}
	objs, err := ParsePack(pack, idLen, bulkLimits())
	switch {
	case err == nil:
		return objs, nil
	case errors.Is(err, errPackBound):
		return nil, aerr.New(aerr.BoundExceeded, "upstream pack larger than the bounds")
	}
	return nil, aerr.New(aerr.Unavailable, "upstream answer unreadable")
}
