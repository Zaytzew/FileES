package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRepoPauseIsDurableIndependentAndDrainsAdmittedCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pauses.json")
	p := &SyncPause{}
	if err := p.LoadRepoPauses(path); err != nil {
		t.Fatal(err)
	}
	commit, err := p.Enter(t.Context(), "a", true)
	if err != nil {
		t.Fatal(err)
	}
	a, leaveA, err := p.EnterPull(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	b, leaveB, err := p.EnterPull(t.Context(), "b")
	if err != nil {
		t.Fatal(err)
	}
	defer leaveB()
	if err := p.SetRepo("a", true); err != nil {
		t.Fatal(err)
	}
	select {
	case <-PullPauseSignal(a):
	default:
		t.Fatal("matching pull was not stopped")
	}
	select {
	case <-PullPauseSignal(b):
		t.Fatal("other WC stopped")
	default:
	}
	if a.Err() != nil {
		t.Fatal("pause canceled metadata/receipt context")
	}
	if paused, draining := p.RepoStatus("a"); !paused || !draining {
		t.Fatal(paused, draining)
	}
	leaveA()
	leaveA()
	if _, draining := p.RepoStatus("a"); !draining {
		t.Fatal("admitted commit not counted")
	}
	commit()
	commit()
	if _, draining := p.RepoStatus("a"); draining {
		t.Fatal("drain never completed")
	}
	if _, err := p.Enter(t.Context(), "a", true); !errors.Is(err, ErrSyncPaused) {
		t.Fatal(err)
	}
	other, err := p.Enter(t.Context(), "b", true)
	if err != nil {
		t.Fatal(err)
	}
	other()
	p.SetManual(true)
	p.SetManual(false)
	if paused, _ := p.RepoStatus("a"); !paused {
		t.Fatal("global resume erased WC pause")
	}
	restarted := &SyncPause{}
	if err := restarted.LoadRepoPauses(path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := restarted.EnterPull(t.Context(), "a"); !errors.Is(err, ErrSyncPaused) {
		t.Fatal(err)
	}
	if err := restarted.SetRepo("a", false); err != nil {
		t.Fatal(err)
	}
	_, leave, err := restarted.EnterPull(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	leave()
}

func TestRepoPausePersistFailureDoesNotAcknowledgeOrResume(t *testing.T) {
	p := &SyncPause{}
	path := filepath.Join(t.TempDir(), "state", "pauses.json")
	if err := p.LoadRepoPauses(path); err != nil {
		t.Fatal(err)
	}
	// A regular file where the parent directory must be: deterministic on all OSes.
	if err := os.WriteFile(filepath.Dir(path), []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := p.SetRepo("a", true); err == nil {
		t.Fatal("ACKed failed pause write")
	}
	if paused, _ := p.RepoStatus("a"); paused {
		t.Fatal("failed pause changed gate")
	}
	if err := os.Remove(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	if err := p.SetRepo("a", true); err != nil {
		t.Fatal(err)
	}
	// A directory at the destination prevents atomic replacement without deleting it.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := p.SetRepo("a", false); err == nil {
		t.Fatal("ACKed failed resume write")
	}
	if paused, _ := p.RepoStatus("a"); !paused {
		t.Fatal("failed resume opened gate")
	}
}

func TestRepoPauseCorruptionFailsClosedAndGlobalStopsPulls(t *testing.T) {
	p := &SyncPause{}
	path := filepath.Join(t.TempDir(), "pauses.json")
	if err := os.WriteFile(path, []byte(`{"schema":"wrong","paused":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := p.LoadRepoPauses(path); err == nil {
		t.Fatal("accepted corrupt durable intent")
	}
	ctx, leave, err := p.EnterPull(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	p.SetManual(true)
	select {
	case <-PullPauseSignal(ctx):
	default:
		t.Fatal("global pause did not stop pull")
	}
	if ctx.Err() != nil {
		t.Fatal("pause canceled context")
	}
}
