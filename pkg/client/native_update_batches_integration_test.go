//go:build native_svn_probe && (windows || linux)

package client

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"filees/internal/svnurl"
)

func TestNativeLargeDeletedDirectoryRefreshAndRestart(t *testing.T) {
	helper := os.Getenv("FILEES_SVN_PROBE")
	if helper == "" {
		t.Fatal("FILEES_SVN_PROBE required")
	}
	root := t.TempDir()
	repo, wc := filepath.Join(root, "repo"), filepath.Join(root, "wc")
	if out, err := exec.Command(nativeFixtureTool(t, "svnadmin"), "create", repo).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	url := svnurl.File(repo)
	newClient := func() *execClient {
		return New(Options{NativeSVNPath: helper, SvnPath: filepath.Join(root, "absent-cli.exe")}).(*execClient)
	}
	c := newClient()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := c.Checkout(t.Context(), url, wc)
	must(err)
	must(os.Mkdir(filepath.Join(wc, ".filees"), 0700))
	dirs, files, targets := []string{}, []string{}, []string{"keep.txt"}
	must(os.WriteFile(filepath.Join(wc, "keep.txt"), []byte("committed original\n"), 0600))
	for i := range 589 {
		dir := fmt.Sprintf("d%04d", i)
		file := dir + "/photo.txt"
		must(os.Mkdir(filepath.Join(wc, dir), 0700))
		must(os.WriteFile(filepath.Join(wc, filepath.FromSlash(file)), []byte("first\n"), 0600))
		dirs, files = append(dirs, dir), append(files, file)
		targets = append(targets, dir, file)
	}
	_, err = c.Add(t.Context(), wc, targets)
	must(err)
	_, rev, err := c.CommitWithRevision(t.Context(), wc, url, targets, "seed large directory deletion", false)
	must(err)
	if rev != 1 {
		t.Fatal(rev)
	}
	// Descendant-only commits leave directory nodes at their earlier base.
	for _, file := range files {
		must(os.WriteFile(filepath.Join(wc, filepath.FromSlash(file)), []byte("second\n"), 0600))
	}
	_, rev, err = c.CommitWithRevision(t.Context(), wc, url, files, "mixed revision children", false)
	must(err)
	if rev != 2 {
		t.Fatal(rev)
	}
	must(os.WriteFile(filepath.Join(wc, "keep.txt"), []byte("unsent local edit\n"), 0600))
	// Every recursive removal is confined to a directory just created above
	// under this test's private working copy, never an owner repository.
	for _, dir := range dirs {
		must(os.RemoveAll(filepath.Join(wc, dir)))
	}
	// A fresh client models restart: no per-process progress is required.
	c = newClient()
	out, err := c.UpdateDepthEmpty(t.Context(), wc, dirs)
	must(err)
	conflicts, valid := UpdateConflicts(out)
	if !valid || len(conflicts) != 0 {
		t.Fatalf("refresh receipt: %s", out)
	}
	for _, file := range files {
		if _, err := os.Stat(filepath.Join(wc, filepath.FromSlash(file))); !os.IsNotExist(err) {
			t.Fatalf("depth-empty restored deleted content %s: %v", file, err)
		}
	}
	_, err = c.Delete(t.Context(), wc, dirs)
	must(err)
	c = newClient() // Scheduling is durable across another process lifetime.
	_, rev, err = c.CommitWithRevision(t.Context(), wc, url, dirs, "finish retained deletions", false)
	must(err)
	if rev != 3 {
		t.Fatal(rev)
	}
	rows, err := c.Status(t.Context(), wc, nil)
	must(err)
	for _, row := range rows {
		if row.Item != "normal" && row.Item != "unversioned" && !(row.Path == "keep.txt" && row.Item == "modified") {
			t.Fatalf("retained deletion did not finish: %+v", row)
		}
	}
	data, err := os.ReadFile(filepath.Join(wc, "keep.txt"))
	must(err)
	if string(data) != "unsent local edit\n" {
		t.Fatal("local edit overwritten")
	}
	for _, query := range []struct{ rev, path, want string }{
		{"2", "d0000/photo.txt", "second\n"},
		{"3", "keep.txt", "committed original\n"},
	} {
		data, err := exec.Command(nativeFixtureTool(t, "svn"), "cat", "-r", query.rev, url+"/"+query.path+"@"+query.rev).CombinedOutput()
		if err != nil || string(data) != query.want {
			t.Fatalf("history/local edit isolation: %v %s", err, data)
		}
	}
}
