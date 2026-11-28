package ghapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/agentd/internal/aerr"
	"github.com/go-vcs/gitproto/pktline"
)

// packAnswer wraps a pack in a protocol v2 fetch answer, in sideband 1 chunks.
func packAnswer(pack []byte) []byte {
	return packResponse(pack, func(w *pktline.Writer, p []byte) {
		for len(p) > 0 {
			n := min(len(p), 60000)
			_ = w.Sideband(1, p[:n])
			p = p[n:]
		}
		_ = w.Flush()
	})
}

func fixturePack(t *testing.T) ([]byte, []string) {
	t.Helper()
	pack, err := os.ReadFile(filepath.Join("testdata", "packs", "ofs.pack"))
	if err != nil {
		t.Fatal(err)
	}
	ids, err := os.ReadFile(filepath.Join("testdata", "packs", "ofs.ids"))
	if err != nil {
		t.Fatal(err)
	}
	return pack, strings.Fields(string(ids))
}

func TestFetchTreesAsksForTheTreesOnly(t *testing.T) {
	pack, ids := fixturePack(t)
	var req http.Request
	var body []byte
	c := gitServer(t, 200, packAnswer(pack), &req, &body)
	objs, err := c.FetchTrees(context.Background(), "o/r", ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != len(ids) {
		t.Fatalf("%d objects, want %d", len(objs), len(ids))
	}
	for _, want := range []string{"command=fetch", "object-format=sha1", "filter blob:none", "want " + ids[0], "deepen 1", "ofs-delta", "done"} {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("request lacks %q: %q", want, body)
		}
	}
	if req.URL.Path != "/o/r.git/git-upload-pack" || req.Header.Get("Git-Protocol") != "version=2" || !strings.HasPrefix(req.Header.Get("Authorization"), "Basic ") {
		t.Errorf("%s %v", req.URL.Path, req.Header)
	}
	if strings.Contains(req.URL.String(), "tok") || bytes.Contains(body, []byte("tok")) {
		t.Error("the token is outside the Authorization header")
	}
}

func TestFetchBlobsAsksByNameWithoutFilter(t *testing.T) {
	pack, ids := fixturePack(t)
	var req http.Request
	var body []byte
	c := gitServer(t, 200, packAnswer(pack), &req, &body)
	if _, err := c.FetchBlobs(context.Background(), "o/r", ids[:3]); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte("filter")) || bytes.Contains(body, []byte("deepen")) {
		t.Errorf("a blobs request has a filter or a depth: %q", body)
	}
	for _, id := range ids[:3] {
		if !bytes.Contains(body, []byte("want "+id)) {
			t.Errorf("no want %s", id)
		}
	}
}

func TestBulkRefusesBadInputBeforeAnyRequest(t *testing.T) {
	_, ids := fixturePack(t)
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	t.Cleanup(srv.Close)
	c, _ := New(srv.URL, "tok")
	_ = c.SetGitURL(srv.URL)
	ctx := context.Background()
	many := make([]string, MaxBulkWants+1)
	for i := range many {
		many[i] = ids[0]
	}
	for name, err := range map[string]error{
		"bad repo":     second(c.FetchTrees(ctx, "../x", ids[0])),
		"short commit": second(c.FetchTrees(ctx, "o/r", "abc")),
		"no ids":       second(c.FetchBlobs(ctx, "o/r", nil)),
		"too many":     second(c.FetchBlobs(ctx, "o/r", many)),
		"bad id":       second(c.FetchBlobs(ctx, "o/r", []string{ids[0], "zz"})),
		"mixed length": second(c.FetchBlobs(ctx, "o/r", []string{ids[0], strings.Repeat("a", 64)})),
	} {
		if aerr.As(err).Reason != aerr.Malformed {
			t.Errorf("%s: %v", name, err)
		}
	}
	if hits != 0 {
		t.Errorf("%d requests for refused input", hits)
	}
	nogit, _ := New(srv.URL, "tok")
	if _, err := nogit.FetchTrees(ctx, "o/r", ids[0]); aerr.As(err).Reason != aerr.UnsupportedBackend {
		t.Errorf("no git endpoint: %v", err)
	}
}

func second[T any](_ T, err error) error { return err }

func TestBulkErrorMappings(t *testing.T) {
	pack, ids := fixturePack(t)
	pk := func(f func(*pktline.Writer)) []byte {
		var b bytes.Buffer
		f(pktline.NewWriter(&b))
		return b.Bytes()
	}
	corrupt := append([]byte(nil), pack...)
	corrupt[len(corrupt)-1] ^= 1
	for name, tc := range map[string]struct {
		status int
		body   []byte
		reason string
	}{
		"not our ref":  {200, pk(func(w *pktline.Writer) { _ = w.Text("ERR upload-pack: not our ref " + ids[0]) }), aerr.NotFound},
		"404":          {404, []byte("no"), aerr.NotFound},
		"server error": {500, []byte("x"), aerr.Unavailable},
		"garbage":      {200, []byte("not a pkt-line"), aerr.Unavailable},
		"bad trailer":  {200, packAnswer(corrupt), aerr.Unavailable},
		"not a pack":   {200, packAnswer([]byte("this is not a pack at all, no")), aerr.Unavailable},
	} {
		c := gitServer(t, tc.status, tc.body, nil, nil)
		_, err := c.FetchTrees(context.Background(), "o/r", ids[0])
		if aerr.As(err).Reason != tc.reason {
			t.Errorf("%s: %v, want %s", name, err, tc.reason)
		}
	}
}

// An answer past the wire bound is refused, not buffered.
func TestBulkWireBoundIsARefusal(t *testing.T) {
	chunk := bytes.Repeat([]byte{'x'}, 60000)
	big := packResponse(nil, func(w *pktline.Writer, _ []byte) {
		for n := 0; n <= maxTreesWire/len(chunk)+1; n++ {
			_ = w.Sideband(1, chunk)
		}
	})
	c := gitServer(t, 200, big, nil, nil)
	if _, err := c.FetchTrees(context.Background(), "o/r", strings.Repeat("a", 40)); aerr.As(err).Reason != aerr.BoundExceeded {
		t.Errorf("an answer past the wire bound: %v", err)
	}
}

func TestBulkDoesNotFollowRedirects(t *testing.T) {
	hit := make(chan string, 1)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit <- r.Header.Get("Authorization")
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	c, _ := New(srv.URL, "tok")
	_ = c.SetGitURL(srv.URL)
	if _, err := c.FetchTrees(context.Background(), "o/r", strings.Repeat("a", 40)); err == nil {
		t.Error("a redirect was taken for an answer")
	}
	select {
	case a := <-hit:
		t.Errorf("the redirect target was reached (Authorization %q)", a)
	default:
	}
}
