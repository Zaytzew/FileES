package commit

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filees/pkg/client"
	"filees/pkg/errmap"
	"filees/pkg/talk"
)

type failingConflictWriter struct {
	bytes.Buffer
	syncErr, closeErr error
	synced, closed    bool
}

func (w *failingConflictWriter) Sync() error  { w.synced = true; return w.syncErr }
func (w *failingConflictWriter) Close() error { w.closed = true; return w.closeErr }

func TestConflictCopyRequiresSuccessfulSyncAndClose(t *testing.T) {
	for _, tc := range []struct {
		name     string
		syncErr  error
		closeErr error
	}{
		{name: "sync", syncErr: errors.New("disk full")},
		{name: "close", closeErr: errors.New("delayed allocation failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := &failingConflictWriter{syncErr: tc.syncErr, closeErr: tc.closeErr}
			if err := copyConflictContents(out, bytes.NewBufferString("local data")); err == nil {
				t.Fatal("copy accepted a destination durability failure")
			}
			if !out.closed || (tc.syncErr == nil && !out.synced) {
				t.Fatalf("writer lifecycle: synced=%v closed=%v", out.synced, out.closed)
			}
		})
	}
}

type revisionClient struct {
	remote                                    int64
	local                                     int64
	update                                    int
	resolved                                  []string
	accept                                    string
	status                                    []client.StatusEntry
	remoteErr, localErr, updateErr, statusErr error
	// updateErrOnce, when set, returns updateErr only on the first Update
	// call and nil after - simulating a stale working-copy lock that a
	// Cleanup call between the two clears.
	updateErrOnce bool
	cleanupCalls  int
	cleanupErr    error
	// theirs, when set, is what "theirs-full" writes into a resolved file,
	// as Subversion does with the server version.
	theirs     string
	updateHook func() error
}

func (c *revisionClient) ConflictDetails(context.Context, string, string) ([]client.ConflictDetail, error) {
	return []client.ConflictDetail{{Type: "tree"}}, nil
}

func (c *revisionClient) Revision(_ context.Context, target string) (int64, error) {
	if filepath.IsAbs(target) {
		return c.local, c.localErr
	}
	return c.remote, c.remoteErr
}
func (c *revisionClient) Update(context.Context, string) (string, error) {
	c.update++
	if c.updateHook != nil {
		return "", c.updateHook()
	}
	if c.updateErrOnce && c.update > 1 {
		return "", nil
	}
	return "", c.updateErr
}

func TestPollShutdownDoesNotJournalCanceledUpdate(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cause        error
		cancelParent bool
		wantError    bool
	}{
		{"shutdown", context.Canceled, true, false},
		{"independent timeout", context.DeadlineExceeded, false, true},
		{"independent failure during shutdown", errors.New("disk read failure"), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cli := &revisionClient{remote: 8, local: 7}
			cli.updateHook = func() error {
				if tc.cancelParent {
					cancel()
				}
				return &client.NativeFailure{Verb: "update", Exit: tc.cause}
			}
			var journal bytes.Buffer
			s := &Service{Cli: cli, RepoURL: "svn://example/repo", Logger: talk.With("poll-cancel-test"), ErrSink: errmap.NewSink(&journal, "fixture")}
			wc := t.TempDir()
			head := filepath.Join(wc, "head.rev")
			if err := os.WriteFile(head, []byte("7\n"), 0600); err != nil {
				t.Fatal(err)
			}
			s.pollOnce(ctx, wc, head)
			if (journal.Len() > 0) != tc.wantError {
				t.Fatalf("journal=%s", journal.String())
			}
			b, err := os.ReadFile(head)
			if err != nil || string(b) != "7\n" || cli.cleanupCalls != 0 || cli.update != 1 {
				t.Fatalf("failed update changed state or retried: %q %v %+v", b, err, cli)
			}
		})
	}
}

func (*revisionClient) UpdateDepthEmpty(context.Context, string, []string) (string, error) {
	return "", nil
}
func (*revisionClient) GetInfo(context.Context, string) (string, error) {
	return "", nil
}
func (*revisionClient) Checkout(context.Context, string, string) (string, error) {
	return "", nil
}
func (c *revisionClient) Cleanup(context.Context, string) (string, error) {
	c.cleanupCalls++
	return "", c.cleanupErr
}
func (c *revisionClient) Status(context.Context, string, []string) ([]client.StatusEntry, error) {
	return c.status, c.statusErr
}
func (*revisionClient) Add(context.Context, string, []string) (string, error) {
	return "", nil
}
func (*revisionClient) Delete(context.Context, string, []string) (string, error) {
	return "", nil
}
func (*revisionClient) Commit(context.Context, string, []string, string) (string, error) {
	return "", nil
}
func (*revisionClient) CommitKeepLocks(context.Context, string, []string, string) (string, error) {
	return "", nil
}
func (*revisionClient) Lock(context.Context, string, []string) (string, error) {
	return "", nil
}
func (*revisionClient) LockWithComment(context.Context, string, []string, string, bool) (string, error) {
	return "", nil
}
func (*revisionClient) Unlock(context.Context, string, []string) (string, error) {
	return "", nil
}
func (*revisionClient) LockInfo(context.Context, string, string) (*client.LockInfo, error) {
	return nil, nil
}
func (*revisionClient) PropGet(context.Context, string, string, []string) (string, error) {
	return "", nil
}
func (*revisionClient) PropSet(context.Context, string, string, string, []string) (string, error) {
	return "", nil
}
func (*revisionClient) PropDel(context.Context, string, string, []string) (string, error) {
	return "", nil
}
func (*revisionClient) PropList(context.Context, string, string) (map[string]bool, error) {
	return nil, nil
}

func (c *revisionClient) Resolve(_ context.Context, wc string, paths []string, accept string) (string, error) {
	c.resolved = append(c.resolved, paths...)
	c.accept = accept
	if c.theirs != "" {
		for _, rel := range paths {
			if err := os.WriteFile(filepath.Join(wc, filepath.FromSlash(rel)), []byte(c.theirs), 0o644); err != nil {
				return "", err
			}
		}
	}
	return "", nil
}

// A working copy left locked by an interrupted update must not fail every
// following poll forever. pkg/clientview.Sync already applies this cleanup-
// then-retry-once for the service working copy (2026-09-03 report); this is
// the same fix for an ordinary attached repo's periodic poll, added after
// reproducing the stuck-forever failure live, 2026-09-26.
func TestPollRecoversFromLockedWorkingCopy(t *testing.T) {
	wc := t.TempDir()
	cli := revisionClient{
		remote:        8,
		local:         7,
		updateErr:     errors.New("svn: E155004: Working copy '" + wc + "' locked"),
		updateErrOnce: true,
	}
	s := &Service{Cli: &cli, RepoURL: "svn://example/repo", Logger: talk.With("poll-lock-test")}
	s.pollOnce(t.Context(), wc, filepath.Join(wc, "head.rev"))
	if cli.cleanupCalls != 1 {
		t.Fatalf("cleanup calls = %d, want 1", cli.cleanupCalls)
	}
	if cli.update != 2 {
		t.Fatalf("update calls = %d, want 2 (initial + retry after cleanup)", cli.update)
	}
}

// A lock that survives its own cleanup is a different fault: pollOnce must
// not retry a second time or loop, only report it once.
func TestPollDoesNotLoopWhenCleanupCannotClearTheLock(t *testing.T) {
	wc := t.TempDir()
	cli := revisionClient{
		remote:    8,
		local:     7,
		updateErr: errors.New("svn: E155004: Working copy '" + wc + "' locked"),
	}
	s := &Service{Cli: &cli, RepoURL: "svn://example/repo", Logger: talk.With("poll-lock-test")}
	s.pollOnce(t.Context(), wc, filepath.Join(wc, "head.rev"))
	if cli.cleanupCalls != 1 {
		t.Fatalf("cleanup calls = %d, want 1", cli.cleanupCalls)
	}
	if cli.update != 2 {
		t.Fatalf("update calls = %d, want 2 (initial + one retry, never more)", cli.update)
	}
}

func TestReconcileUpdateConflictsPreservesLocalCopy(t *testing.T) {
	wc := t.TempDir()
	rel := "docs/report.txt"
	abs := filepath.Join(wc, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("local version"), 0o644); err != nil {
		t.Fatal(err)
	}
	cli := &revisionClient{theirs: "server version"}
	unresolved := -1
	service := &Service{Cli: cli, Logger: talk.With("startup-reconcile-test"), OnConflicts: func(n int) { unresolved = n }}

	service.ReconcileUpdateConflicts(context.Background(), wc, "   C docs/report.txt\n")

	if len(cli.resolved) != 1 || cli.resolved[0] != rel || cli.accept != "theirs-full" {
		t.Fatalf("Resolve = paths %v accept %q", cli.resolved, cli.accept)
	}
	matches, err := filepath.Glob(filepath.Join(wc, kolizjeDir, "*_lokalne", "docs", "report (* UTC).txt"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("saved copies = %v, err = %v", matches, err)
	}
	b, err := os.ReadFile(matches[0])
	if err != nil || string(b) != "local version" {
		t.Fatalf("saved local copy = %q, err = %v", b, err)
	}
	if _, err := os.Stat(matches[0] + ".meta"); err != nil {
		t.Fatalf("conflict metadata: %v", err)
	}
	if unresolved != 0 {
		t.Fatalf("unresolved conflicts = %d, want 0", unresolved)
	}
}

func TestPollOnceUpdatesPublicStatus(t *testing.T) {
	wc := t.TempDir()
	cli := &revisionClient{remote: 62, local: 61}
	var head int64
	var observed int64
	var synced time.Time
	var operations []string
	service := &Service{
		Cli: cli, RepoURL: "svn://example/repo", Logger: talk.With("poll-status-test"),
		OnHeadRevision:    func(rev int64) { head = rev },
		OnHeadObservation: func(rev int64) { observed = rev },
		OnLastSync:        func(ts time.Time) { synced = ts },
		OnCurrentOperation: func(op *string) {
			if op == nil {
				operations = append(operations, "")
			} else {
				operations = append(operations, *op)
			}
		},
	}

	service.pollOnce(context.Background(), wc, filepath.Join(wc, ".filees", "state", "head.rev"))

	if head != 62 || observed != 62 || synced.IsZero() {
		t.Fatalf("status callbacks: head=%d synced=%v", head, synced)
	}
	if len(operations) != 2 || operations[0] != "sync" || operations[1] != "" {
		t.Fatalf("operations = %#v, want [sync clear]", operations)
	}
}

func TestPollOncePersistsRevisionWhenWorkingCopyAlreadyAtHead(t *testing.T) {
	wc := t.TempDir()
	path := filepath.Join(wc, ".filees", "state", "head.rev")
	cli := &revisionClient{remote: 61, local: 61}
	service := &Service{Cli: cli, RepoURL: "svn://example/repo", Logger: talk.With("poll-test")}

	service.pollOnce(context.Background(), wc, path)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "61\n" {
		t.Fatalf("head.rev = %q, want 61", data)
	}
	if cli.update != 0 {
		t.Fatalf("Update calls = %d, want 0", cli.update)
	}
}

func TestPollHeadObservationDoesNotUseLocalFallback(t *testing.T) {
	for _, mode := range []string{"behind", "empty", "remote-failed", "local-failed"} {
		t.Run(mode, func(t *testing.T) {
			wc := t.TempDir()
			cli := &revisionClient{remote: 7, local: 9}
			if mode == "empty" {
				cli.remote = 0
			}
			if mode == "remote-failed" {
				cli.remoteErr = errors.New("offline")
			}
			if mode == "local-failed" {
				cli.localErr = errors.New("local unavailable")
			}
			observed := int64(-1)
			display := int64(-1)
			s := &Service{Cli: cli, RepoURL: "svn://example/repo", Logger: talk.With("observation-test"), OnHeadObservation: func(r int64) { observed = r }, OnHeadRevision: func(r int64) { display = r }}
			s.pollOnce(t.Context(), wc, filepath.Join(wc, ".filees", "state", "head.rev"))
			if mode == "remote-failed" {
				if observed != -1 {
					t.Fatal("failed read recorded", observed)
				}
			} else if observed != cli.remote {
				t.Fatal("local revision used as observation", observed, display)
			}
		})
	}
}

func TestPollOnceDefersUpdateForLocallyMissingPath(t *testing.T) {
	wc := t.TempDir()
	cli := &revisionClient{
		remote: 62,
		local:  61,
		status: []client.StatusEntry{{Path: "renamed/source.txt", Item: "missing"}},
	}
	service := &Service{Cli: cli, RepoURL: "svn://example/repo", Logger: talk.With("poll-test")}

	service.pollOnce(context.Background(), wc, filepath.Join(wc, "head.rev"))

	if cli.update != 0 {
		t.Fatalf("Update calls = %d, want 0 while a path is locally missing", cli.update)
	}
}
