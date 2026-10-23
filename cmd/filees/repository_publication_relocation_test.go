package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"filees/internal/wcmove"
	"filees/pkg/commit"
	"filees/pkg/config"
	"filees/pkg/localrepo"
	"os"
	"path/filepath"
	"testing"
)

func publicationMoveFixture(t *testing.T) queuedMoveFixture {
	t.Helper()
	f, _ := recoveryMoveFixture(t)
	dir := filepath.Join(f.record.LocalPath, ".filees", "commit_cache")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"schema": "filees.commit-intent/v1", "id": "6d618af0-b0f3-4818-9286-beb2077afaf4", "repo_id": f.record.RepoID, "repo_url": f.record.RepoURL, "wc": f.record.LocalPath, "phase": "attempting", "first_revision": 513, "revision": 0, "paths": []string{"draft.txt"}})
	if err := os.WriteFile(filepath.Join(dir, "transaction.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.record.LocalPath, ".svn", "filees-native-writer-v1"), []byte("filees.native-writer/v1\n6d618af0-b0f3-4818-9286-beb2077afaf4\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestPublicationRelocationCrossVolumeRestartThenRebind(t *testing.T) {
	f := publicationMoveFixture(t)
	before, _ := os.ReadFile(filepath.Join(f.record.LocalPath, ".filees", "commit_cache", "transaction.json"))
	f.p.moveWorkingCopy = func(string, string) error { return crossDeviceFixture() }
	f.execute(t, nil)
	f.assertMoved(t)
	r, _ := f.p.local.Get(f.record.OperationID)
	if r.PublicationRelocationProof == "" || r.PublicationRelocationSource != f.record.LocalPath {
		t.Fatal("lost private binding", r)
	}
	raw, _ := os.ReadFile(filepath.Join(r.LocalPath, ".filees", "commit_cache", "transaction.json"))
	if !bytes.Equal(raw, before) {
		t.Fatal("copy rewrote unfinished publication before activation")
	}
	store, err := localrepo.Open(f.storePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := finishPublicationRelocation(store, config.Repo{ServerID: r.ServerID, ID: r.RepoID, RepoURL: r.RepoURL, LocalPath: r.LocalPath}); err != nil {
		t.Fatal(err)
	}
	r, _ = store.Get(r.OperationID)
	if r.PublicationRelocationProof != "" || !commit.HasUnresolvedCommit(r.LocalPath) {
		t.Fatal("binding not acknowledged or HOLD retired", r)
	}
	raw, _ = os.ReadFile(filepath.Join(r.LocalPath, ".filees", "commit_cache", "transaction.json"))
	var v map[string]any
	_ = json.Unmarshal(raw, &v)
	if v["wc"] != r.LocalPath || v["phase"] != "attempting" {
		t.Fatal(v)
	}
}

func TestPublicationRelocationLateMutationAfterDrainIsRefused(t *testing.T) {
	f := publicationMoveFixture(t)
	f.execute(t, func() {
		_ = os.WriteFile(filepath.Join(f.record.LocalPath, ".svn", "filees-native-writer-v1"), []byte("filees.native-writer/v1\nforeign\n"), 0600)
	})
	r, _ := f.p.local.Get(f.record.OperationID)
	if r.LocalPath != f.record.LocalPath || r.State != localrepo.StateAttached || !r.RelocationQueued {
		t.Fatal("changed evidence activated", r)
	}
	if _, err := os.Stat(f.record.PendingLocalPath); !os.IsNotExist(err) {
		t.Fatal("target created for changed publication")
	}
}

func TestPublicationRelocationRestartBeforeActivation(t *testing.T) {
	f := publicationMoveFixture(t)
	r, err := f.p.local.StartQueuedRelocation(f.record)
	if err != nil {
		t.Fatal(err)
	}
	r, err = f.p.bindPublicationRelocation(r)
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
	r, _ = f.p.local.Get(r.OperationID)
	if err = finishPublicationRelocation(f.p.local, config.Repo{ServerID: r.ServerID, ID: r.RepoID, RepoURL: r.RepoURL, LocalPath: r.LocalPath}); err != nil {
		t.Fatal(err)
	}
	if !commit.HasUnresolvedCommit(r.LocalPath) {
		t.Fatal("restart cleared HOLD")
	}
}

func TestPublicationRelocationRollbackClearsOnlyPrivateLocationProof(t *testing.T) {
	f := publicationMoveFixture(t)
	r, err := f.p.local.StartQueuedRelocation(f.record)
	if err != nil {
		t.Fatal(err)
	}
	r, err = f.p.bindPublicationRelocation(r)
	if err != nil {
		t.Fatal(err)
	}
	r, err = f.p.local.FailRelocation(r.OperationID, errors.New("fixture rename refused"))
	if err != nil {
		t.Fatal(err)
	}
	if r.PublicationRelocationProof != "" || r.PublicationRelocationSource != "" || !commit.HasUnresolvedCommit(r.LocalPath) {
		t.Fatal("rollback lost publication or stranded binding", r)
	}
}

func TestPublicationRelocationAcceptsOnlyExplicitOrdinaryRecovery(t *testing.T) {
	f := publicationMoveFixture(t)
	if relocationMutationBlocked(f.record) {
		t.Fatal("valid ordinary publication cannot travel with explicit recovery consent")
	}
	ordinary := f.record
	ordinary.RelocationPreserveRecovery = false
	if !relocationMutationBlocked(ordinary) {
		t.Fatal("ordinary move bypassed unfinished publication")
	}
	anchor := f.record
	anchor.Anchor = true
	if !relocationMutationBlocked(anchor) {
		t.Fatal("CFAPI publication gained untested bypass")
	}
}
