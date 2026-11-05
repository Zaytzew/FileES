package commit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRecoveryResolutionKeepsFencesAndSkipsBusyWriter(t *testing.T) {
	wc := t.TempDir()
	s := &Service{Cli: &statusClient{}}
	s.BindWorkingCopy("repo", wc)
	called := false
	op := func() error {
		called = true
		if s.wcOpMu.TryLock() {
			s.wcOpMu.Unlock()
			t.Fatal("writer not held")
		}
		return nil
	}
	if err := s.WithRecoveryResolution(t.Context(), wc, op); !errors.Is(err, ErrWorkingCopyRecoveryPending) {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.setWorkingCopyRecovery(wc, "blocked", errors.New("retained")); err != nil {
		t.Fatal(err)
	}
	if err := s.WithRecoveryResolution(t.Context(), wc, op); err != nil || !called {
		t.Fatal(err)
	}
	if !HasPendingWorkingCopyRecovery(wc) || !s.workingRecoveryRequired.Load() {
		t.Fatal("resolution cleared recovery fence")
	}
	s.wcOpMu.Lock()
	err := s.WithRecoveryResolution(t.Context(), wc, op)
	s.wcOpMu.Unlock()
	if !errors.Is(err, ErrLocalStatusBusy) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.WithRecoveryResolution(ctx, wc, op); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s.commitWriterBlocked = true
	if err := s.WithRecoveryResolution(t.Context(), wc, op); !errors.Is(err, ErrLocalStatusBusy) {
		t.Fatal(err)
	}
	s.commitWriterBlocked = false
	if err := os.WriteFile(filepath.Join(wc, ".filees", "state", RecoveryPreservePendingName), []byte("corrupt request"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecoverWorkingCopy(t.Context(), wc); !errors.Is(err, ErrWorkingCopyRecoveryPending) {
		t.Fatal("pending preservation replayed SVN", err)
	}
}
