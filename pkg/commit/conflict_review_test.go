package commit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"filees/internal/svnurl"
	"filees/pkg/client"
	"filees/pkg/errcat"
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

func TestConflictReviewWaitsForWriterBeforeInventory(t *testing.T) {
	wc := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		cli := &conflictInventoryClient{entries: []client.StatusEntry{{Path: "one.dwg", Conflicted: true}}}
		s := &Service{Cli: cli, wc: wc, repoID: "fixture"}
		s.wcOpMu.Lock()
		done := make(chan error, 1)
		go func() {
			review, err := s.ReviewConflicts(t.Context())
			if err == nil && (review.Total != 1 || len(review.Conflicts) != 1 || review.Conflicts[0].Path != "one.dwg") {
				err = errors.New("expected the fresh conflict after releasing the writer")
			}
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("review did not wait for the writer: %v", err)
		default:
		}
		s.wcOpMu.Unlock()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestConflictReviewStopsWaitingWithoutReadingOrClearingCount(t *testing.T) {
	wc := t.TempDir()
	for _, cancelEarly := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			c := &conflictInventoryClient{err: errors.New("must not reach the SVN status call")}
			s := &Service{Cli: c, wc: wc, repoID: "fixture"}
			s.unresolvedConflicts.Store(1)
			s.wcOpMu.Lock()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			start := time.Now()
			go func() {
				_, err := s.ReviewConflicts(ctx)
				done <- err
			}()
			synctest.Wait()
			want, target := errcat.KeyConflictReviewBusy, ErrLocalStatusBusy
			if cancelEarly {
				cancel()
				want, target = errcat.KeyConflictReviewReadInterrupted, context.Canceled
			}
			err := <-done
			var fault errcat.Fault
			if !errors.Is(err, target) || !errors.As(err, &fault) || fault.Key != want {
				t.Fatalf("got %v; expected %v / %v", err, target, want)
			}
			if !cancelEarly && time.Since(start) != conflictReviewWriterWait {
				t.Fatalf("wait was not bounded to %v; elapsed %v", conflictReviewWriterWait, time.Since(start))
			}
			s.wcOpMu.Unlock()
			synctest.Wait()
			if s.unresolvedConflicts.Load() != 1 || !s.wcOpMu.TryLock() {
				t.Fatal("failed/cancelled review changed the count or left a writer")
			}
			s.wcOpMu.Unlock()
		})
	}
}

func TestConflictReviewReportsLocalGatesBeforeStatus(t *testing.T) {
	for _, tc := range []struct {
		name    string
		key     errcat.Key
		arrange func(*testing.T, *Service)
	}{
		{"unconfirmed writer", errcat.KeyConflictReviewWriterUnconfirmed, func(_ *testing.T, s *Service) { s.commitWriterBlocked = true }},
		{"unbound copy", errcat.KeyConflictReviewNotReady, func(_ *testing.T, s *Service) { s.wc = "" }},
		{"recovery in memory", errcat.KeyConflictReviewLocalRecovery, func(_ *testing.T, s *Service) { s.workingRecoveryRequired.Store(true) }},
		{"durable rename decision", errcat.KeyConflictReviewLocalRecovery, func(t *testing.T, s *Service) {
			if err := os.MkdirAll(caseRenameStateDir(s.wc), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(caseRenameIntentPath(s.wc), []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{Cli: &conflictInventoryClient{err: errors.New("must not read SVN")}, wc: t.TempDir(), repoID: "fixture"}
			tc.arrange(t, s)
			review, err := s.ReviewConflicts(t.Context())
			var fault errcat.Fault
			if review != nil || !errors.As(err, &fault) || fault.Key != tc.key {
				t.Fatalf("got %+v, %v; expected %s", review, err, tc.key)
			}
		})
	}
}
