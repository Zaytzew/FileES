package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"filees/internal/wcmove"
	"filees/pkg/clientprofile"
	"filees/pkg/localrepo"
)

func crossDeviceFixture() error {
	code := syscall.Errno(18)
	if runtime.GOOS == "windows" {
		code = 17
	}
	return &os.LinkError{Op: "rename", Old: "source", New: "target", Err: code}
}

func TestCrossVolumeMoveUsesExistingLifecycle(t *testing.T) {
	f := newQueuedMoveFixture(t)
	old := f.record.LocalPath
	target := f.record.PendingLocalPath
	f.p.moveWorkingCopy = func(string, string) error { return crossDeviceFixture() }
	go func() { q := <-f.events; q.Result <- nil }()
	f.p.runOne(t.Context(), f.record.OperationID)
	got, _ := f.p.local.Get(f.record.OperationID)
	if got.State != localrepo.StateAttached || got.LocalPath != target || got.RelocationCopyJournal != "" {
		t.Fatalf("lifecycle=%+v", got)
	}
	if b, e := os.ReadFile(filepath.Join(target, "draft.txt")); e != nil || string(b) != "unpublished" {
		t.Fatalf("bytes=%q err=%v", b, e)
	}
	if _, e := os.Stat(old); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("source remains", e)
	}
	select {
	case attached := <-f.events:
		if attached.Quiesce || attached.Repo.LocalPath != target {
			t.Fatal(attached)
		}
	default:
		t.Fatal("no target attachment")
	}
}

func TestCrossVolumeMoveResumesAfterTargetRenameBeforeLifecycleSwitch(t *testing.T) {
	f := newQueuedMoveFixture(t)
	r, e := f.p.local.StartQueuedRelocation(f.record)
	if e != nil {
		t.Fatal(e)
	}
	r, e = f.p.local.BeginRelocationCopy(r.OperationID)
	if e != nil {
		t.Fatal(e)
	}
	m, e := wcmove.Open(r.RelocationCopyJournal, r.LocalPath, r.PendingLocalPath)
	if e != nil {
		t.Fatal(e)
	}
	if e = m.Prepare(t.Context()); e != nil {
		t.Fatal(e)
	}
	// Fresh store + provisioner, as after a daemon crash. The old source is
	// absent but the transfer receipt proves why target/retained both exist.
	local, e := localrepo.Open(f.storePath)
	if e != nil {
		t.Fatal(e)
	}
	p := newDaemonProvisioner(local, f.p.provisioning, []clientprofile.Profile{{ServerID: r.ServerID}})
	p.attachments = f.events
	p.newAttachmentSVN = f.p.newAttachmentSVN
	go func() { q := <-f.events; q.Result <- nil }()
	p.runOne(context.Background(), r.OperationID)
	got, _ := local.Get(r.OperationID)
	if got.State != localrepo.StateAttached || got.LocalPath != r.PendingLocalPath || got.RelocationCopyJournal != "" {
		t.Fatalf("resume=%+v", got)
	}
}

func TestCrossDeviceDoesNotRetryRenameForFiveSeconds(t *testing.T) {
	n := 0
	err := moveWorkingCopyWithRetry(t.Context(), "s", "d", func(string, string) error { n++; return crossDeviceFixture() })
	if !wcmove.IsCrossDevice(err) || n != 1 {
		t.Fatalf("err=%v attempts=%d", err, n)
	}
}

func TestAnchorCrossDevicePreflightRefusalRestoresSourceWithoutCopyReceipt(t *testing.T) {
	f := newQueuedMoveFixture(t)
	if err := markFixtureAnchor(f); err != nil {
		t.Fatal(err)
	}
	f.p.moveWorkingCopy = func(string, string) error { return crossDeviceFixture() }
	f.p.quiesceAnchor = func(context.Context, localrepo.Record) error { return nil }
	wakes := 0
	f.p.anchorChanged = func() { wakes++ }
	// This fixture is deliberately NOT a registered Windows point. It must
	// refuse before the forward-only receipt and restore normal preparation.
	f.execute(t, nil)
	r, _ := f.p.local.Get(f.record.OperationID)
	if r.State != localrepo.StateAttached || r.LocalPath != f.record.LocalPath || r.RelocationCopyJournal != "" || r.LastError == "" || wakes != 1 {
		t.Fatalf("unsafe preflight refusal: %+v wakes=%d", r, wakes)
	}
	if b, err := os.ReadFile(filepath.Join(r.LocalPath, "draft.txt")); err != nil || string(b) != "unpublished" {
		t.Fatal("source changed", err)
	}
}

func TestCrossVolumeMoveOnRealVolumes(t *testing.T) {
	parent := os.Getenv("FILEES_MOVE_OTHER_VOLUME")
	if parent == "" {
		t.Skip("set FILEES_MOVE_OTHER_VOLUME for native cross-volume acceptance")
	}
	if !filepath.IsAbs(parent) {
		t.Fatal("absolute test parent required")
	}
	f := newQueuedMoveFixture(t)
	if filepath.VolumeName(f.record.LocalPath) == filepath.VolumeName(parent) {
		t.Skip("fixture needs two volumes")
	}
	root, err := os.MkdirTemp(parent, "filees-crossfs-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	}) // only this test's freshly allocated directory
	if _, err = f.p.local.FailRelocation(f.record.OperationID, errors.New("native fixture target")); err != nil {
		t.Fatal(err)
	}
	r, err := f.p.local.BeginRelocation(f.record.ServerID, f.record.RepoID, filepath.Join(root, "Moved-Łódź"), true)
	if err != nil {
		t.Fatal(err)
	}
	go func() { q := <-f.events; q.Result <- nil }()
	f.p.runOne(t.Context(), r.OperationID)
	got, _ := f.p.local.Get(r.OperationID)
	if got.State != localrepo.StateAttached || got.LocalPath != r.PendingLocalPath || got.RelocationCopyJournal != "" {
		t.Fatalf("native move=%+v", got)
	}
	if b, e := os.ReadFile(filepath.Join(got.LocalPath, "draft.txt")); e != nil || string(b) != "unpublished" {
		t.Fatalf("native bytes=%q err=%v", b, e)
	}
	if _, e := os.Stat(r.LocalPath); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("native source still exists", e)
	}
}

func TestCrossVolumeCleanupResumesAfterDurableSwitch(t *testing.T) {
	f := newQueuedMoveFixture(t)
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
	active, err := f.p.local.CompleteRelocation(r.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.p.local.BeginDetach(active.ServerID, active.RepoID, false); err == nil {
		t.Fatal("detach overtook retained-source cleanup")
	}
	if err = os.WriteFile(filepath.Join(active.LocalPath, "draft.txt"), []byte("new target edit"), 0600); err != nil {
		t.Fatal(err)
	}
	local, err := localrepo.Open(f.storePath)
	if err != nil {
		t.Fatal(err)
	}
	p := newDaemonProvisioner(local, f.p.provisioning, nil)
	p.cleanupCrossVolumeMove(t.Context(), active)
	done, _ := local.Get(active.OperationID)
	if done.RelocationCopyJournal != "" {
		t.Fatal("cleanup marker retained", done)
	}
	if b, e := os.ReadFile(filepath.Join(active.LocalPath, "draft.txt")); e != nil || string(b) != "new target edit" {
		t.Fatal(string(b), e)
	}
	if _, e := os.Stat(m.Retained); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("old snapshot retained", e)
	}
}

func TestCrossVolumeReceiptCannotRollbackToGuessedSource(t *testing.T) {
	f := newQueuedMoveFixture(t)
	r, err := f.p.local.StartQueuedRelocation(f.record)
	if err != nil {
		t.Fatal(err)
	}
	r, err = f.p.local.BeginRelocationCopy(r.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.p.local.FailRelocation(r.OperationID, errors.New("ordinary rollback")); err == nil {
		t.Fatal("cross-volume intent rolled back")
	}
	got, _ := f.p.local.Get(r.OperationID)
	if got.State != localrepo.StateRelocating || got.RelocationCopyJournal == "" {
		t.Fatal(got)
	}
}
