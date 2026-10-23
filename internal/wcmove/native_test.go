package wcmove

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRealSVNWorkingCopyPreservesDraftAndCanCommitAfterMove(t *testing.T) {
	cli := os.Getenv("FILEES_MOVE_TEST_SVN")
	admin := os.Getenv("FILEES_MOVE_TEST_SVNADMIN")
	if cli == "" || admin == "" {
		t.Skip("set explicit fixture svn/svnadmin tools for native WC acceptance")
	}
	root := t.TempDir()
	source := filepath.Join(root, "wc")
	target := filepath.Join(root, "moved")
	repo := filepath.Join(root, "repo")
	run := func(tool string, args ...string) string {
		t.Helper()
		out, err := exec.Command(tool, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v %s", tool, args, err, out)
		}
		return string(out)
	}
	run(admin, "create", repo)
	u := &url.URL{Scheme: "file", Path: filepath.ToSlash(repo)}
	if runtime.GOOS == "windows" {
		u.Path = "/" + u.Path
	}
	run(cli, "checkout", u.String(), source)
	if err := os.WriteFile(filepath.Join(source, "tracked.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run(cli, "add", filepath.Join(source, "tracked.txt"))
	run(cli, "commit", "-m", "isolated seed", source)
	if err := os.WriteFile(filepath.Join(source, "tracked.txt"), []byte("local changes\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "draft.txt"), []byte("unversioned draft"), 0600); err != nil {
		t.Fatal(err)
	}
	before := run(cli, "diff", source)
	m, err := Open(filepath.Join(root, "private", "move.json"), source, target)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	after := run(cli, "diff", target)
	if strings.ReplaceAll(before, filepath.ToSlash(source), "WC") != strings.ReplaceAll(after, filepath.ToSlash(target), "WC") {
		t.Fatalf("diff changed before=%s after=%s", before, after)
	}
	run(cli, "commit", "-m", "isolated post-move commit", target)
	// Only the retained snapshot is retired. Target may now have a newer .svn DB
	// and must not be compared against or overwritten with the stale snapshot.
	if err = m.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b, e := os.ReadFile(filepath.Join(target, "draft.txt")); e != nil || string(b) != "unversioned draft" {
		t.Fatal(string(b), e)
	}
	if out := run(cli, "cat", u.String()+"/tracked.txt"); out != "local changes\n" {
		t.Fatalf("committed bytes=%q", out)
	}
}
