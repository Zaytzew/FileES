//go:build native_svn_probe && (windows || linux)

package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"filees/internal/svnurl"
)

func TestNativeSiblingStatusesMatchSeparateReads(t *testing.T) {
	root := t.TempDir()
	repo, wc, src := filepath.Join(root, "repo"), filepath.Join(root, "wc"), filepath.Join(root, "src")
	run := func(tool string, args ...string) {
		t.Helper()
		if out, e := exec.CommandContext(t.Context(), nativeFixtureTool(t, tool), args...).CombinedOutput(); e != nil {
			t.Fatalf("%s: %v: %s", tool, e, out)
		}
	}
	write := func(p, body string) {
		t.Helper()
		if e := os.WriteFile(p, []byte(body), 0600); e != nil {
			t.Fatal(e)
		}
	}
	dirs := []string{"a", "ab", "c", "space d"}
	for _, d := range dirs {
		if e := os.MkdirAll(filepath.Join(src, d), 0700); e != nil {
			t.Fatal(e)
		}
		write(filepath.Join(src, d, "item.txt"), "base")
	}
	run("svnadmin", "create", repo)
	run("svn", "import", "-q", "-m", "fixture", src, svnurl.File(repo))
	run("svn", "checkout", "-q", svnurl.File(repo), wc)
	helper := os.Getenv("FILEES_SVN_PROBE")
	if helper == "" {
		t.Fatal("FILEES_SVN_PROBE required")
	}
	c := New(Options{NativeSVNPath: helper, SvnPath: filepath.Join(root, "no-cli")}).(*execClient)
	var separate, grouped time.Duration
	for round := range 6 {
		if round == 1 {
			write(filepath.Join(wc, "a", "item.txt"), "local edit")
			run("svn", "propset", "filees:probe", "changed", filepath.Join(wc, "ab", "item.txt"))
			write(filepath.Join(wc, "c", "new.txt"), "not added")
		}
		var want, got []StatusEntry
		single := func() {
			start := time.Now()
			for _, d := range dirs {
				rows, e := c.LocalSubtreeStatus(t.Context(), wc, d)
				if e != nil {
					t.Fatal(e)
				}
				want = append(want, rows...)
			}
			separate += time.Since(start)
		}
		batch := func() {
			start := time.Now()
			var e error
			got, e = c.LocalSiblingStatuses(t.Context(), wc, dirs)
			if e != nil {
				t.Fatal(e)
			}
			grouped += time.Since(start)
		}
		if round%2 == 0 {
			single()
			batch()
		} else {
			batch()
			single()
		}
		if !slices.Equal(got, want) {
			t.Fatalf("batch changed rows: %v vs %v", got, want)
		}
		if round > 0 {
			byPath := map[string]StatusEntry{}
			for _, row := range got {
				byPath[filepath.ToSlash(row.Path)] = row
			}
			if byPath["a/item.txt"].Item != "modified" || byPath["ab/item.txt"].Props != "modified" || byPath["c/new.txt"].Item != "unversioned" {
				t.Fatalf("lost local change: %v", got)
			}
		}
	}
	for _, bad := range [][]string{{".", "a"}, {"a", "a/b"}, {"a", "A"}, {"a", "../ab"}, {"a", "ab", "c", "d", "e"}} {
		if _, e := c.LocalSiblingStatuses(t.Context(), wc, bad); e == nil {
			t.Fatal("accepted invalid selection", bad)
		}
	}
	t.Logf("six rounds, identical rows: 24 separate helper invocations %s; 6 grouped %s", separate, grouped)
}
