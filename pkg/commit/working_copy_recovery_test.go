package commit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"filees/pkg/client"
	contract "filees/pkg/contract/v1"
	"filees/pkg/runtime"
)

func TestRetainedDecisionSurvivesRestartWithoutRepeatingSVNUpdate(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	decision := client.NewProjectionConflict(54, []client.ProjectionConflict{
		{Path: "Camera/one.jpg", Reason: client.ProjectionRemoteDeleted},
		{Path: "Camera/two.jpg", Reason: client.ProjectionRemoteChanged},
	})
	var problem error = decision
	c := &projectionCompletionClient{revisionClient: &revisionClient{}, complete: func() error { return problem }}
	var statuses []string
	var last *contract.WorkingCopyRecoveryStatus
	start := func() *Service {
		s := &Service{Cli: c, Anchor: true, OnWorkingCopyRecovery: func(p *contract.WorkingCopyRecoveryStatus) {
			last = p
			if p != nil {
				statuses = append(statuses, p.Phase)
			}
		}}
		s.BindWorkingCopy("repo", wc)
		return s
	}
	s := start()
	if _, err := s.RecoverWorkingCopy(t.Context(), wc); !IsWorkingCopyRecoveryWaiting(err) {
		t.Fatal(err)
	}
	if last == nil || last.Phase != "decision_required" || last.Revision != 54 || last.RetainedTotal != 2 || len(last.Retained) != 2 || last.Detail != "" {
		t.Fatal(last)
	}
	beforeCleanup, beforeUpdate := c.cleanupCalls, c.update
	statuses = nil
	s = start()
	for i := 0; i < 3; i++ {
		if _, err := s.RecoverWorkingCopy(t.Context(), wc); !IsWorkingCopyRecoveryWaiting(err) {
			t.Fatal(err)
		}
	}
	if c.cleanupCalls != beforeCleanup || c.update != beforeUpdate || len(statuses) != 3 {
		t.Fatal("replayed SVN while awaiting the same decision", statuses, c.cleanupCalls, c.update)
	}
	for _, phase := range statuses {
		if phase != "decision_required" {
			t.Fatal("fictitious running progress", statuses)
		}
	}
	problem = errors.New("fixture inspection unavailable")
	if _, err := s.RecoverWorkingCopy(t.Context(), wc); err == nil || !hasRetainedDecision(wc) || last.Phase != "blocked" || len(last.Retained) != 2 {
		t.Fatal("failed observation erased decision", err, last)
	}
	if c.cleanupCalls != beforeCleanup || c.update != beforeUpdate {
		t.Fatal("replayed SVN after failed observation")
	}
	if err := s.tryCommitMode(t.Context(), wc, true); !errors.Is(err, ErrWorkingCopyRecoveryPending) {
		t.Fatal("publication crossed fence", err)
	}
	// A fresh projection success is only a prerequisite, not an ACK of recovery.
	problem = nil
	c.updateErr = errors.New("fixture update failed")
	if _, err := s.RecoverWorkingCopy(t.Context(), wc); err == nil || !HasPendingWorkingCopyRecovery(wc) {
		t.Fatal(err)
	}
	c.updateErr = nil
	if _, err := s.RecoverWorkingCopy(t.Context(), wc); err != nil || HasPendingWorkingCopyRecovery(wc) || last != nil {
		t.Fatal(err, last)
	}
}

func TestRetainedDecisionInventoryIsBoundedAndNotInferredFromText(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	var last *contract.WorkingCopyRecoveryStatus
	s := &Service{OnWorkingCopyRecovery: func(p *contract.WorkingCopyRecoveryStatus) { last = p }}
	var files []client.ProjectionConflict
	for i := 0; i < 300; i++ {
		files = append(files, client.ProjectionConflict{Path: fmt.Sprintf("file-%03d", i), Reason: client.ProjectionUnverified})
	}
	if err := s.setWorkingCopyRecovery(wc, "blocked", client.NewProjectionConflict(54, files)); err != nil {
		t.Fatal(err)
	}
	if last.RetainedTotal != 300 || len(last.Retained) != 256 || !hasRetainedDecision(wc) {
		t.Fatal(last)
	}
	if err := s.setWorkingCopyRecovery(wc, "blocked", errors.New("local reconciliation needs a decision")); err != nil {
		t.Fatal(err)
	}
	if last.Phase != "blocked" || len(last.Retained) != 0 || hasRetainedDecision(wc) {
		t.Fatal(last)
	}
	if IsWorkingCopyRecoveryWaiting(errors.New("retained local file differs")) {
		t.Fatal("parsed error text")
	}
}

func TestDeferredPausedRecoveryRunsBeforeUnchangedHead(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	pause := &runtime.SyncPause{}
	pause.SetManual(true)
	c := &revisionClient{local: 512, remote: 512}
	s := &Service{Cli: c, Pause: pause, RepoURL: "svn://fixture/repo"}
	s.BindWorkingCopy("repo", wc)
	s.DeferWorkingCopyRecovery()
	s.pollOnce(t.Context(), wc, filepath.Join(wc, ".filees", "state", "head.rev"))
	if c.cleanupCalls != 0 || HasPendingWorkingCopyRecovery(wc) {
		t.Fatal("paused recovery mutated WC")
	}
	pause.SetManual(false)
	if err := s.tryCommit(t.Context(), wc); !errors.Is(err, ErrWorkingCopyRecoveryPending) {
		t.Fatal("publication crossed deferred fence", err)
	}
	s.pollOnce(t.Context(), wc, filepath.Join(wc, ".filees", "state", "head.rev"))
	if c.cleanupCalls != 1 || c.update != 1 || s.workingRecoveryRequired.Load() || HasPendingWorkingCopyRecovery(wc) {
		t.Fatal("unchanged HEAD hid paused startup recovery")
	}
}

func TestRepoPausedPullLeavesDurableFenceAndResumesBeforeHeadShortcut(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	pause := &runtime.SyncPause{}
	c := &revisionClient{local: 1, remote: 2}
	c.updateHook = func() error {
		if err := pause.SetRepo("repo", true); err != nil {
			t.Fatal(err)
		}
		return client.ErrPullPaused
	}
	var progress *contract.WorkingCopyRecoveryStatus
	s := &Service{Cli: c, Pause: pause, RepoURL: "svn://fixture/repo", OnWorkingCopyRecovery: func(p *contract.WorkingCopyRecoveryStatus) { progress = p }}
	s.BindWorkingCopy("repo", wc)
	s.pollOnce(t.Context(), wc, filepath.Join(wc, ".filees", "state", "head.rev"))
	if !HasPendingWorkingCopyRecovery(wc) || progress == nil || progress.Phase != "waiting" {
		t.Fatal("pause lost recovery", progress)
	}
	if err := s.tryCommit(t.Context(), wc); err != nil && !errors.Is(err, runtime.ErrSyncPaused) {
		t.Fatal("paused publication admitted", err)
	}
	// Restart the service; partial update may already have advanced the root.
	c.local, c.updateHook = c.remote, nil
	s = &Service{Cli: c, Pause: pause, RepoURL: "svn://fixture/repo"}
	s.BindWorkingCopy("repo", wc)
	s.pollOnce(t.Context(), wc, filepath.Join(wc, ".filees", "state", "head.rev"))
	if c.cleanupCalls != 0 {
		t.Fatal("paused restart changed WC")
	}
	if err := pause.SetRepo("repo", false); err != nil {
		t.Fatal(err)
	}
	s.pollOnce(t.Context(), wc, filepath.Join(wc, ".filees", "state", "head.rev"))
	if c.cleanupCalls != 1 || c.update != 2 || HasPendingWorkingCopyRecovery(wc) {
		t.Fatal("HEAD shortcut lost unfinished work")
	}
}

func TestReadOnlyPullPauseResumesThroughSameRecoveryFence(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	c := &revisionClient{updateErr: client.ErrPullPaused}
	s := &Service{Cli: c}
	s.BindWorkingCopy("repo", wc)
	if _, err := s.ReceiveWorkingCopy(t.Context(), wc); !errors.Is(err, client.ErrPullPaused) || !HasPendingWorkingCopyRecovery(wc) {
		t.Fatal(err)
	}
	c.updateErr = nil
	if _, err := s.ReceiveWorkingCopy(t.Context(), wc); err != nil || HasPendingWorkingCopyRecovery(wc) || c.cleanupCalls != 1 {
		t.Fatal(err)
	}
}

func TestPullPauseDuringBusyUpdateRetryStillLeavesRecovery(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	c := &revisionClient{local: 1, remote: 2}
	c.updateHook = func() error {
		if c.update == 1 {
			return errors.New("svn: E155004: Working copy locked")
		}
		return client.ErrPullPaused
	}
	s := &Service{Cli: c, RepoURL: "svn://fixture/repo"}
	s.BindWorkingCopy("repo", wc)
	s.pollOnce(t.Context(), wc, filepath.Join(wc, ".filees", "state", "head.rev"))
	if c.update != 2 || !HasPendingWorkingCopyRecovery(wc) {
		t.Fatal("retry lost deferred pause", c.update)
	}
}

func TestWorkingCopyRecoveryRetriesBeforeUnchangedHeadShortcut(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	c := &revisionClient{local: 51, remote: 51, cleanupErr: errors.New("cloud file access denied")}
	var status *contract.WorkingCopyRecoveryStatus
	s := &Service{Cli: c, Anchor: true, RepoURL: "svn://fixture/repo", OnWorkingCopyRecovery: func(p *contract.WorkingCopyRecoveryStatus) { status = p }}
	s.BindWorkingCopy("repo", wc)
	if _, err := s.RecoverWorkingCopy(t.Context(), wc); err == nil || !HasPendingWorkingCopyRecovery(wc) || status == nil || status.Phase != "blocked" {
		t.Fatal("failure was lost", err, status)
	}
	if err := s.tryCommitMode(t.Context(), wc, true); !errors.Is(err, ErrWorkingCopyRecoveryPending) {
		t.Fatal("publication crossed recovery fence", err)
	}
	// New service simulates a restart. Only the durable marker remains.
	c.cleanupErr = nil
	s = &Service{Cli: c, Anchor: true, RepoURL: "svn://fixture/repo", OnWorkingCopyRecovery: func(p *contract.WorkingCopyRecoveryStatus) { status = p }}
	s.BindWorkingCopy("repo", wc)
	s.pollOnce(t.Context(), wc, filepath.Join(wc, ".filees", "state", "head.rev"))
	if c.cleanupCalls != 2 || c.update != 1 || HasPendingWorkingCopyRecovery(wc) || status != nil {
		t.Fatal("unchanged HEAD hid unfinished work", c.cleanupCalls, c.update, status)
	}
}

func TestWorkingCopyRecoveryCancellationKeepsFence(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	c := &revisionClient{updateHook: func() error { cancel(); return context.Canceled }}
	var status *contract.WorkingCopyRecoveryStatus
	s := &Service{Cli: c, Anchor: true, OnWorkingCopyRecovery: func(p *contract.WorkingCopyRecoveryStatus) { status = p }}
	_, err := s.RecoverWorkingCopy(ctx, wc)
	if !errors.Is(err, context.Canceled) || !HasPendingLocalMutation(wc) || status == nil || status.Phase != "waiting" {
		t.Fatal(err, status)
	}
}

func TestWorkingCopyRecoveryCannotLoseFenceOnPersistenceFailure(t *testing.T) {
	wc := t.TempDir()
	s := &Service{Cli: &revisionClient{}, Anchor: true}
	if _, err := s.RecoverWorkingCopy(t.Context(), wc); err == nil {
		t.Fatal("missing state directory admitted")
	}
	if !s.workingRecoveryRequired.Load() {
		t.Fatal("persistence error cleared volatile fence")
	}
	if err := s.tryCommitMode(t.Context(), wc, true); !errors.Is(err, ErrWorkingCopyRecoveryPending) {
		t.Fatal(err)
	}
}

func TestWorkingCopyRecoveryDoesNotFenceTheCommitItAwaits(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	c := &revisionClient{status: []client.StatusEntry{{Path: "user-deleted.txt", Item: "missing"}}}
	s := &Service{Cli: c, Anchor: true}
	_, err := s.RecoverWorkingCopy(t.Context(), wc)
	if !IsWorkingCopyRecoveryWaiting(err) || HasPendingWorkingCopyRecovery(wc) || s.workingRecoveryRequired.Load() || c.update != 0 {
		t.Fatal("cleaned queue blocked local publication", err, c.update)
	}
}

type incomingMoveClient struct {
	*revisionClient
	rev           int64
	targetUpdates int
}

func (c *incomingMoveClient) ReceivedMissingFileRevision(context.Context, string, string, string) (int64, error) {
	return c.rev, nil
}
func (c *incomingMoveClient) UpdateReceivedMissingFile(_ context.Context, wc, path string, rev int64) error {
	if path != "plan.pdf" || rev != 264 || !HasPendingWorkingCopyRecovery(wc) {
		return errors.New("wrong target or missing recovery fence")
	}
	c.targetUpdates++
	c.status = nil
	return nil
}

func TestPollSparseMixedBaseReceivesMoveBeforeUpdate(t *testing.T) {
	for _, proven := range []bool{false, true} {
		wc := t.TempDir()
		state := filepath.Join(wc, ".filees", "state")
		if err := os.MkdirAll(state, 0700); err != nil {
			t.Fatal(err)
		}
		c := &incomingMoveClient{revisionClient: &revisionClient{local: 33, remote: 264, status: []client.StatusEntry{{Path: "plan.pdf", Item: "missing", Props: "none"}}}}
		if proven {
			c.rev = 264
		}
		s := &Service{Cli: c, Anchor: true, RepoURL: "svn://fixture/repo", cachePath: filepath.Join(wc, ".filees", "commit_cache", "cache.json")}
		s.BindWorkingCopy("repo", wc)
		s.pollOnce(t.Context(), wc, filepath.Join(state, "head.rev"))
		if HasPendingWorkingCopyRecovery(wc) || proven && (c.targetUpdates != 1 || c.update != 1) || !proven && (c.targetUpdates != 0 || c.update != 0) {
			t.Fatalf("proven=%t targeted=%d updated=%d", proven, c.targetUpdates, c.update)
		}
	}
}

type projectionCompletionClient struct {
	*revisionClient
	complete func() error
}

func (c *projectionCompletionClient) CompleteWorkingCopyProjection(context.Context, string) error {
	return c.complete()
}

func TestWorkingCopyRecoveryKeepsFenceUntilVirtualViewIsRestored(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	restored, cleared := false, false
	c := &projectionCompletionClient{revisionClient: &revisionClient{}, complete: func() error {
		if !HasPendingWorkingCopyRecovery(wc) {
			t.Fatal("view restored outside pending fence")
		}
		if !restored {
			return errors.New("local restore obstruction")
		}
		return nil
	}}
	s := &Service{Cli: c, Anchor: true, OnWorkingCopyRecovery: func(p *contract.WorkingCopyRecoveryStatus) {
		if p == nil {
			cleared = true
		}
	}}
	if _, err := s.RecoverWorkingCopy(t.Context(), wc); err == nil || cleared || !HasPendingWorkingCopyRecovery(wc) {
		t.Fatal("premature completion", err)
	}
	restored = true
	if _, err := s.RecoverWorkingCopy(t.Context(), wc); err != nil || !cleared || HasPendingWorkingCopyRecovery(wc) {
		t.Fatal("restored view did not finish", err)
	}
}
