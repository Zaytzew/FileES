package main

import (
	"bytes"
	"errors"
	"filees/internal/wcmove"
	"filees/pkg/clientview"
	"filees/pkg/commit"
	"filees/pkg/config"
	"filees/pkg/localrepo"
	"filees/pkg/reposupervisor"
	"os"
	"path/filepath"
	"testing"
)

func recoveryMoveFixture(t *testing.T) (queuedMoveFixture, []byte) {
	t.Helper()
	f := newQueuedMoveFixture(t)
	if _, err := f.p.local.FailRelocation(f.record.OperationID, errors.New("replace test intent")); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(f.record.LocalPath, ".filees", "state")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"schema":"filees.working-copy-recovery/v1","root":"old","phase":"blocked","detail":"disk full"}`)
	if err := os.WriteFile(filepath.Join(state, "working-copy-recovery.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := f.service.BeginRecoveryRelocate(f.record.ServerID, f.record.RepoID, f.record.PendingLocalPath)
	if err != nil {
		t.Fatal(err)
	}
	f.record, _ = f.p.local.Get(result.OperationID)
	return f, raw
}

func TestRecoveryRelocationPreservesFenceAndConsentAcrossRestart(t *testing.T) {
	f, raw := recoveryMoveFixture(t)
	local, err := localrepo.Open(f.storePath)
	if err != nil {
		t.Fatal(err)
	}
	f.p.local = local
	r, _ := local.Get(f.record.OperationID)
	if !r.RelocationPreserveRecovery || relocationMutationBlocked(r) {
		t.Fatal(r)
	}
	ordinary := r
	ordinary.RelocationPreserveRecovery = false
	if !relocationMutationBlocked(ordinary) {
		t.Fatal("ordinary relocation bypassed recovery")
	}
	f.p.moveWorkingCopy = func(string, string) error { return crossDeviceFixture() }
	f.execute(t, nil)
	f.assertMoved(t)
	got, _ := local.Get(r.OperationID)
	if got.RelocationPreserveRecovery || !commit.HasPendingWorkingCopyRecovery(got.LocalPath) {
		t.Fatal("recovery silently cleared", got)
	}
	after, err := os.ReadFile(filepath.Join(got.LocalPath, ".filees", "state", "working-copy-recovery.json"))
	if err != nil || !bytes.Equal(raw, after) {
		t.Fatal("marker changed", err)
	}
}

func TestRecoveryRelocationResumesAfterTargetReady(t *testing.T) {
	f, raw := recoveryMoveFixture(t)
	r, err := f.p.local.StartQueuedRelocation(f.record)
	if err != nil {
		t.Fatal(err)
	}
	r, err = f.p.local.BeginRelocationCopy(r.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	m, err := wcmove.Open(r.RelocationCopyJournal, r.LocalPath, r.PendingLocalPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.p.local, err = localrepo.Open(f.storePath)
	if err != nil {
		t.Fatal(err)
	}
	f.execute(t, nil)
	f.assertMoved(t)
	got, err := os.ReadFile(filepath.Join(r.PendingLocalPath, ".filees", "state", "working-copy-recovery.json"))
	if err != nil || !bytes.Equal(raw, got) {
		t.Fatal("resumed move lost recovery", err)
	}
}

func TestRecoveryRelocationNeverBypassesReceiptedMutations(t *testing.T) {
	for _, name := range []string{commit.RemoteTreePendingName, commit.RemoteFileDeletePendingName, commit.FileReleasePendingName, "transaction.json"} {
		t.Run(name, func(t *testing.T) {
			f, _ := recoveryMoveFixture(t)
			dir := filepath.Join(f.record.LocalPath, ".filees", "state")
			if name == "transaction.json" {
				dir = filepath.Join(f.record.LocalPath, ".filees", "commit_cache")
			}
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte("unresolved"), 0600); err != nil {
				t.Fatal(err)
			}
			if !relocationMutationBlocked(f.record) {
				t.Fatal("receipt bypassed")
			}
			f.p.runOne(t.Context(), f.record.OperationID)
			if len(f.events) != 0 {
				t.Fatal("blocked move started")
			}
		})
	}
}

func TestRecoveryRelocationRechecksReceiptAfterDrain(t *testing.T) {
	f, _ := recoveryMoveFixture(t)
	f.execute(t, func() {
		if err := os.WriteFile(filepath.Join(f.record.LocalPath, ".filees", "state", commit.RemoteTreePendingName), []byte("late receipt"), 0600); err != nil {
			t.Error(err)
		}
	})
	r, _ := f.p.local.Get(f.record.OperationID)
	if r.LocalPath != f.record.LocalPath || !r.RelocationQueued || r.State != localrepo.StateAttached {
		t.Fatal("late receipt bypassed", r)
	}
}

func TestRecoveryRelocationResumeQuiesceRequiresExactDurableIntent(t *testing.T) {
	f, _ := recoveryMoveFixture(t)
	r, err := f.p.local.StartQueuedRelocation(f.record)
	if err != nil {
		t.Fatal(err)
	}
	q := provisionedAttachment{Repo: config.Repo{ID: r.RepoID, ServerID: r.ServerID}, Quiesce: true, RecoveryMove: &r}
	view := clientview.View{Generation: 5, Repositories: []clientview.Repository{{RepoID: r.RepoID, URL: r.RepoURL, Access: r.Access, State: "active"}}}
	key := reposupervisor.Key{ServerID: r.ServerID, RepoID: r.RepoID}
	starter := &conversionQuiesceStarter{stops: map[reposupervisor.Key]int{}}
	supervisor, _ := reposupervisor.New(starter, nil)
	if err := supervisor.Apply(t.Context(), key.ServerID, view.Generation, []reposupervisor.Desired{{Key: key, Access: r.Access, State: "active", URL: r.RepoURL}}); err != nil {
		t.Fatal(err)
	}
	if err := quiesceProjectedRuntime(t.Context(), supervisor, q, view, map[reposupervisor.Key]repoRuntime{}, f.p.local); err != nil || starter.stops[key] != 1 {
		t.Fatal(err, starter.stops)
	}
	for _, variant := range []string{"absent", "stale", "revoked", "duplicate", "generation", "stop-error"} {
		t.Run(variant, func(t *testing.T) {
			copyQ := q
			copyR := r
			copyQ.RecoveryMove = &copyR
			copyView := view
			copyView.Repositories = append([]clientview.Repository(nil), view.Repositories...)
			switch variant {
			case "absent":
				copyQ.RecoveryMove = nil
			case "stale":
				copyR.PendingLocalPath += "-other"
			case "revoked":
				copyView.Repositories[0].Access = ""
			case "duplicate":
				copyView.Repositories = append(copyView.Repositories, copyView.Repositories[0])
			case "generation":
				copyView.Generation--
			case "stop-error":
				copyView.Generation++
				starter.stopErr = errors.New("child remains alive")
				defer func() { starter.stopErr = nil }()
				if err := supervisor.Apply(t.Context(), key.ServerID, copyView.Generation, []reposupervisor.Desired{{Key: key, Access: r.Access, State: "active", URL: r.RepoURL}}); err != nil {
					t.Fatal(err)
				}
			}
			if err := quiesceProjectedRuntime(t.Context(), supervisor, copyQ, copyView, map[reposupervisor.Key]repoRuntime{}, f.p.local); err == nil {
				t.Fatal("unsafe quiesce accepted")
			}
		})
	}
}
