package commit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"filees/internal/svnurl"
	"filees/pkg/client"
)

func TestReviewCaseFoldedStandingConflictRealSVN(t *testing.T) {
	testReviewCaseFoldedStandingConflict(t, client.New(client.Options{Timeout: 10 * time.Second}))
}

func testReviewCaseFoldedStandingConflict(t *testing.T, cli client.Client) {
	t.Helper()
	for _, tool := range []string{"svn", "svnmucc", "svnadmin"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s unavailable", tool)
		}
	}
	dir := t.TempDir()
	if !foldsCase(t, dir) {
		t.Skip("requires a case-folding filesystem")
	}
	run := func(tool string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), tool, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", tool, args, err, out)
		}
		return string(out)
	}
	wc, repo := filepath.Join(dir, "wc"), filepath.Join(dir, "repo")
	root := svnurl.File(repo)
	nameA, nameB := "CMP_PZT.dwg", "cmp_pzt.dwg"
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for source, contents := range map[string]string{a: "drawing A", b: "drawing B"} {
		if err := os.WriteFile(source, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run("svnadmin", "create", repo)
	run("svnmucc", "-m", "first file", "put", a, root+"/"+nameA)
	run("svn", "checkout", root, wc)
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	run("svnmucc", "-m", "different case", "put", b, root+"/"+nameB)
	run("svn", "--non-interactive", "update", wc)
	total := -1
	s := &Service{Cli: cli, wc: wc, repoID: "fixture", OnConflicts: func(count int) { total = count }}
	s.ReconcileStandingConflicts(t.Context(), wc)
	if _, err := os.Lstat(filepath.Join(wc, "!kolizje")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a case alias was treated as a real local conflict artifact", err)
	}
	review, err := s.ReviewConflicts(t.Context())
	if err != nil || review.Total != 1 || total != 1 || len(review.Conflicts) != 1 {
		t.Fatalf("expected one real unresolved conflict: %+v / %d / %v", review, total, err)
	}
	collision := review.Conflicts[0]
	if collision.Path != nameB || collision.CaseSibling != nameA || collision.Kind != "tree" {
		t.Fatalf("misidentified exact conflict and case alias: %+v", collision)
	}
	run("svnmucc", "-m", "portable name", "mv", root+"/"+nameB, root+"/cmp_pzt-import.dwg")
	s.ReconcileUpdateConflicts(t.Context(), wc, run("svn", "--non-interactive", "update", wc))
	if total != 1 {
		t.Fatal("an update skipping an unresolved conflict cleared the warning")
	}
	for name, want := range map[string]string{nameA: "drawing A", "cmp_pzt-import.dwg": "drawing B"} {
		body, err := os.ReadFile(filepath.Join(wc, name))
		if err != nil || string(body) != want {
			t.Fatalf("drawing changed: %s %q %v", name, body, err)
		}
	}
}

type conflictInventoryClient struct {
	client.Client
	entries []client.StatusEntry
	err     error
}

func (c *conflictInventoryClient) Status(context.Context, string, []string) ([]client.StatusEntry, error) {
	return c.entries, c.err
}

func TestConflictCountRequiresSuccessfulInventoryToClear(t *testing.T) {
	cli := &conflictInventoryClient{entries: []client.StatusEntry{{Path: "missing-dir", Conflicted: true}}}
	count := -1
	wc := t.TempDir()
	s := &Service{Cli: cli, wc: wc, OnConflicts: func(n int) { count = n }}
	s.ReconcileStandingConflicts(t.Context(), wc)
	if count != 1 {
		t.Fatal("missing or directory conflict vanished", count)
	}
	cli.err, cli.entries = errors.New("busy"), nil
	s.ReconcileUpdateConflicts(t.Context(), wc, "no new conflicts")
	if count != 1 {
		t.Fatal("failed inventory was treated as resolution")
	}
	cli.err = nil
	s.ReconcileUpdateConflicts(t.Context(), wc, "no new conflicts")
	if count != 0 {
		t.Fatal("confirmed absence did not clear the warning", count)
	}
}
