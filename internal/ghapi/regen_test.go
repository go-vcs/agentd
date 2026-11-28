package ghapi

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestRegenPacks rebuilds testdata/packs from a throwaway repository, with the
// git on this machine: ofs.pack (OBJ_OFS_DELTA entries), ref.pack (OBJ_REF_DELTA
// entries) and, for each, the ids `git rev-list --objects` says it holds. It runs
// only when REGEN_PACKS=1; TestParsePackGit then holds the parser to them.
func TestRegenPacks(t *testing.T) {
	if os.Getenv("REGEN_PACKS") != "1" {
		t.Skip("REGEN_PACKS is not 1")
	}
	dir := t.TempDir()
	git := func(stdin []byte, args ...string) []byte {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
			"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z")
		cmd.Stdin = bytes.NewReader(stdin)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, errb.String())
		}
		return out.Bytes()
	}
	git(nil, "init", "-q", "-b", "main")
	for v := 0; v < 6; v++ {
		for _, name := range []string{"a.txt", "sub/b.txt"} {
			var b strings.Builder
			for l := 0; l < 300; l++ {
				if l%50 == v {
					fmt.Fprintf(&b, "line %d changed in version %d of %s\n", l, v, name)
				} else {
					fmt.Fprintf(&b, "line %d of the file %s that every version shares\n", l, name)
				}
			}
			p := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		git(nil, "add", "-A")
		git(nil, "commit", "-q", "-m", fmt.Sprintf("version %d", v))
	}
	out := filepath.Join("testdata", "packs")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	var ids []byte
	for _, l := range strings.Split(string(git(nil, "rev-list", "--objects", "main")), "\n") {
		if f := strings.Fields(l); len(f) > 0 {
			ids = append(ids, f[0]+"\n"...)
		}
	}
	for name, flags := range map[string][]string{"ofs": {"--delta-base-offset"}, "ref": nil} {
		args := append([]string{"pack-objects", "--stdout", "--revs", "-q", "--window=50", "--depth=50"}, flags...)
		pack := git([]byte("main\n"), args...)
		if err := os.WriteFile(filepath.Join(out, name+".pack"), pack, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, name+".ids"), ids, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
