package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"filees/pkg/client"
	"filees/pkg/commit"
	"filees/pkg/config"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcserver"
	"filees/pkg/runtime"
	"filees/pkg/talk"
)

type updateOnlyClient struct {
	client.Client
	calls   atomic.Int32
	called  chan struct{}
	infoURL string
	infoErr error
}

func (c *updateOnlyClient) GetInfo(context.Context, string) (string, error) {
	if c.infoErr != nil {
		return "", c.infoErr
	}
	return "URL: " + c.infoURL + "\n", nil
}

func (c *updateOnlyClient) Cleanup(context.Context, string) (string, error) { return "", nil }
func (c *updateOnlyClient) Status(context.Context, string, []string) ([]client.StatusEntry, error) {
	return nil, nil
}

func (c *updateOnlyClient) Update(context.Context, string) (string, error) {
	c.calls.Add(1)
	select {
	case c.called <- struct{}{}:
	default:
	}
	return "updated", nil
}

func TestConfigCheckValidatesWithoutStartingDaemon(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.json")
	// Absolute on the platform running the test. "/tmp/id" is absolute on
	// POSIX and not on Windows, so validation rejected a config this test
	// calls valid - the same class as r954, r965 and r989.
	valid := fmt.Sprintf(`{"transport":{"identity_file":%q,"known_hosts":%q},"repositories":[]}`+"\n",
		filepath.ToSlash(filepath.Join(root, "id")), filepath.ToSlash(filepath.Join(root, "known")))
	if err := os.WriteFile(path, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := cmdConfigCheck([]string{"--config", path}); code != 0 {
		t.Fatalf("valid config exit=%d", code)
	}
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := cmdConfigCheck([]string{"--config", path}); code != 1 {
		t.Fatalf("invalid config exit=%d", code)
	}
}

func TestWireRepoStatusConnectsCommitServiceToPublicSnapshot(t *testing.T) {
	wc := t.TempDir()
	server := ipcserver.New(t.TempDir() + "/filees.sock")
	rs := server.RegisterRepo("repo", "svn://example/repo", wc)
	svc := &commit.Service{}

	wireRepoStatus(svc, rs)
	if svc.Tickets == nil {
		t.Fatal("ticket maker was not wired")
	}

	svc.OnHeadRevision(42)
	now := time.Now().UTC().Truncate(time.Second)
	svc.OnLastSync(now)
	svc.OnConflicts(3)
	op := "commit"
	svc.OnCurrentOperation(&op)
	svc.OnConnectivity("offline")

	snap := rs.Snapshot()
	if snap.HeadRevision != 42 || snap.Conflicts != 3 || snap.LastSyncAt != now.Format(time.RFC3339) {
		t.Fatalf("snapshot not updated: %#v", snap)
	}
	if snap.CurrentOperation == nil || *snap.CurrentOperation != "commit" {
		t.Fatalf("current operation = %#v", snap.CurrentOperation)
	}
	if snap.Connectivity != contract.ConnOffline || snap.State != contract.StateOffline {
		t.Fatalf("offline state not wired: %#v", snap)
	}

	svc.OnCurrentOperation(nil)
	svc.OnConnectivity("online")
	snap = rs.Snapshot()
	if snap.CurrentOperation != nil || snap.Connectivity != contract.ConnOnline || snap.State != contract.StateActive {
		t.Fatalf("online state not wired: %#v", snap)
	}

	live := svc.RecoveryStats()
	want := contract.RecoveryStats{CacheResumed: live.CacheResumed, AlreadyAccepted: live.AlreadyAccepted, CommitBatches: live.CommitBatches}
	if snap.Recovery != want {
		t.Fatalf("recovery stats not wired: snapshot=%#v, service=%#v", snap.Recovery, want)
	}
}

func TestReadOnlyRepoNeverCreatesWatcherOrCommitQueue(t *testing.T) {
	wc := t.TempDir()
	if err := os.Mkdir(filepath.Join(wc, ".svn"), 0o755); err != nil {
		t.Fatal(err)
	}
	fileesDir := filepath.Join(wc, ".filees")
	if err := os.MkdirAll(filepath.Join(fileesDir, "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	server := ipcserver.New(t.TempDir() + "/filees.sock")
	rs := server.RegisterRepoAccess("archive", "svn+ssh://_filees-client@example/archive", wc, "office", contract.AccessReadOnly)
	fake := &updateOnlyClient{called: make(chan struct{}, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runReadOnlyRepo(ctx, config.Repo{ID: "archive", LocalPath: wc, PollInterval: 10 * time.Millisecond}, rs, fake, nil, talk.With("test-readonly"), nil)
	}()

	select {
	case <-fake.called:
	case <-time.After(time.Second):
		t.Fatal("initial svn update not called")
	}
	if err := os.WriteFile(filepath.Join(wc, "local-new.txt"), []byte("local only"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wc, "local-modified.txt"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fake.called:
	case <-time.After(time.Second):
		t.Fatal("periodic svn update not called")
	}

	for _, forbidden := range []string{filepath.Join(fileesDir, "commit_cache"), filepath.Join(fileesDir, "state", "manifest.json")} {
		if _, err := os.Stat(forbidden); !os.IsNotExist(err) {
			t.Fatalf("read-only pipeline created %s: %v", forbidden, err)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("read-only loop did not stop")
	}
	if snap := rs.Snapshot(); snap.Access != contract.AccessReadOnly || snap.State != contract.StateStopping || snap.Cycle.Phase != contract.CycleStopped || snap.Cycle.ID < 2 || snap.Cycle.NextTickAt != "" {
		t.Fatalf("snapshot=%+v", snap)
	}
}

func TestReadOnlyUpdateUsesLocalStatusWriterGuard(t *testing.T) {
	wc := t.TempDir()
	if err := os.Mkdir(filepath.Join(wc, ".svn"), 0755); err != nil {
		t.Fatal(err)
	}
	fake := &updateOnlyClient{called: make(chan struct{}, 1)}
	guard := &commit.Service{Cli: fake}
	guard.BindWorkingCopy("archive", wc)
	server := ipcserver.New(filepath.Join(t.TempDir(), "filees.sock"))
	rs := server.RegisterRepo("archive", "svn://example/archive", wc)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runReadOnlyRepoWithUpdate(ctx, config.Repo{ID: "archive", LocalPath: wc, PollInterval: time.Hour}, rs, fake, nil, talk.With("readonly-guard"), nil, func(ctx context.Context, path string) (string, error) {
			err := guard.WithWorkingCopyWrite(ctx, path, func() error {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			})
			return "", err
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("read-only update did not acquire guard")
	}
	confirmed := false
	err := guard.WithLocalStatus(t.Context(), wc, []string{"file"}, func([]client.StatusEntry) error { confirmed = true; return nil })
	if !errors.Is(err, commit.ErrLocalStatusBusy) || confirmed {
		t.Fatalf("observer entered during read-only update: %v, confirmed=%v", err, confirmed)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("read-only update retained guard on cancellation")
	}
	if err := guard.WithWorkingCopyWrite(t.Context(), wc, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestReadOnlyReleaseRecoveryFenceIsNotOffline(t *testing.T) {
	wc := t.TempDir()
	if err := os.Mkdir(filepath.Join(wc, ".svn"), 0755); err != nil {
		t.Fatal(err)
	}
	server := ipcserver.New(filepath.Join(t.TempDir(), "filees.sock"))
	rs := server.RegisterRepo("archive", "svn://example/archive", wc)
	rs.SetConnectivity(contract.ConnOnline)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	called, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		runReadOnlyRepoWithUpdate(ctx, config.Repo{ID: "archive", LocalPath: wc, PollInterval: time.Hour}, rs, nil, nil, talk.With("release-fence"), nil, func(context.Context, string) (string, error) {
			close(called)
			return "", commit.ErrFileReleasePending
		})
	}()
	<-called
	deadline := time.After(time.Second)
	for {
		snap := rs.Snapshot()
		if snap.Cycle.Phase == contract.CycleWaiting {
			if snap.Connectivity != contract.ConnOnline || snap.State != contract.StateActive || snap.LastSyncAt != "" {
				t.Fatalf("local fence became an offline alarm or successful update: %+v", snap)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("deferred cycle did not finish")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	<-done
}

func TestReadOnlyRepoRequestsLocateAfterWorkingCopyMoves(t *testing.T) {
	parent := t.TempDir()
	wc := filepath.Join(parent, "archive")
	if err := os.MkdirAll(filepath.Join(wc, ".svn"), 0o755); err != nil {
		t.Fatal(err)
	}
	rs := ipcserver.New(t.TempDir()+"/filees.sock").RegisterRepoAccess("archive", "svn+ssh://example/archive", wc, "office", contract.AccessReadOnly)
	fake := &updateOnlyClient{called: make(chan struct{}, 2)}
	done := make(chan struct{})
	go func() {
		runReadOnlyRepo(t.Context(), config.Repo{ID: "archive", LocalPath: wc, PollInterval: time.Hour}, rs, fake, nil, talk.With("test-readonly-move"), nil)
		close(done)
	}()
	select {
	case <-fake.called:
	case <-time.After(time.Second):
		t.Fatal("initial update not called")
	}
	moved := filepath.Join(parent, "archive-moved")
	if err := os.Rename(wc, moved); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("read-only pipeline did not notice moved working copy")
	}
	if _, err := os.Stat(wc); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only pipeline recreated abandoned working-copy root: %v", err)
	}
	snapshot := rs.Snapshot()
	if snapshot.State != contract.StateInteractionRequired || snapshot.CurrentOperation == nil || *snapshot.CurrentOperation != "working_copy_missing" {
		t.Fatalf("moved read-only working copy snapshot=%+v", snapshot)
	}
}

func TestReadOnlyCycleHonoursGeneralPause(t *testing.T) {
	wc := t.TempDir()
	if err := os.Mkdir(filepath.Join(wc, ".svn"), 0700); err != nil {
		t.Fatal(err)
	}
	p := &runtime.SyncPause{}
	p.SetManual(true)
	server := ipcserver.New(t.TempDir())
	state := server.RegisterRepo("docs", "svn://example/docs", wc)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	runReadOnlyRepo(ctx, config.Repo{ID: "docs", LocalPath: wc, PollInterval: time.Millisecond}, state, nil, nil, talk.With("pause-test"), nil, p)
}
