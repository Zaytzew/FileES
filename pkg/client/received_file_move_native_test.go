//go:build native_svn_probe && (windows || linux)

package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"filees/internal/svnurl"
)

func TestNativeReceiveMissingFileMoveInSparseMixedCopy(t *testing.T) {
	root := t.TempDir()
	repo, wc := filepath.Join(root, "repo"), filepath.Join(root, "work")
	run := func(tool string, args ...string) {
		t.Helper()
		cmd := exec.Command(nativeFixtureTool(t, tool), args...)
		if raw, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", tool, err, raw)
		}
	}
	run("svnadmin", "create", repo)
	u := svnurl.File(repo)
	data := filepath.Join(root, "seed.txt")
	if err := os.WriteFile(data, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	run("svnmucc", "-m", "seed", "mkdir", u+"/docs", "put", data, u+"/plan.pdf", "put", data, u+"/keep.txt")
	run("svn", "checkout", "--depth", "empty", u, wc)
	src := filepath.Join(wc, "plan.pdf")
	run("svn", "update", "--parents", src, filepath.Join(wc, "keep.txt"))
	run("svnmucc", "-m", "remote move and unrelated work", "mv", u+"/plan.pdf", u+"/docs/plan.pdf", "mkdir", u+"/other")
	dest := filepath.Join(wc, "docs", "plan.pdf")
	run("svn", "update", "--parents", dest)
	if err := os.Mkdir(filepath.Join(wc, ".filees"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(wc, "keep.txt")
	if err := os.Remove(keep); err != nil {
		t.Fatal(err)
	}
	probe := os.Getenv("FILEES_SVN_PROBE")
	if probe == "" {
		t.Fatal("FILEES_SVN_PROBE required")
	}
	c := New(Options{NativeSVNPath: probe}).(*execClient)
	rev, err := c.ReceivedMissingFileRevision(t.Context(), wc, u, "keep.txt")
	if err != nil || rev != 0 {
		t.Fatalf("ordinary missing file: %d %v", rev, err)
	}
	rev, err = c.ReceivedMissingFileRevision(t.Context(), wc, u, "plan.pdf")
	if err != nil || rev != 2 {
		t.Fatalf("move revision: %d %v", rev, err)
	}
	if err = c.UpdateReceivedMissingFile(t.Context(), wc, "plan.pdf", rev); err != nil {
		t.Fatal(err)
	}
	rows, err := c.Status(t.Context(), wc, nil)
	if err != nil {
		t.Fatal(err)
	}
	sawKeep := false
	for _, r := range rows {
		if r.Path == "plan.pdf" || r.Conflicted {
			t.Fatalf("stale status %+v", r)
		}
		if r.Path == "keep.txt" && r.Item == "missing" {
			sawKeep = true
		}
	}
	if !sawKeep {
		t.Fatal("unrelated local removal lost")
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("source reappeared", err)
	}
	if b, err := os.ReadFile(dest); err != nil || string(b) != "unchanged" {
		t.Fatal("destination changed", err)
	}
}
