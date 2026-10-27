package app

import (
	"testing"

	contract "filees/pkg/contract/v1"
)

func TestRepoPauseAvailabilityAndAttentionPriority(t *testing.T) {
	vm := ViewModel{Connected: true, Capabilities: map[string]bool{contract.CapRepoPause: true}}
	repo := RepoViewModel{ID: "repo", ServerID: "server", Attached: true, LocalPath: "/fixture/wc", State: contract.StateActive, SyncPause: contract.RepoPauseStatus{Paused: true}}
	if !vm.CanPauseRepository(repo) || repo.DisplayState() != RepoDisplayPaused {
		t.Fatal("pause absent")
	}
	for _, problem := range []string{"conflict", "anchor", "recovery", "degraded"} {
		r := repo
		switch problem {
		case "conflict":
			r.Conflicts = 1
		case "anchor":
			r.AnchorRuntime = &contract.AnchorRuntimeStatus{Phase: "failed"}
		case "recovery":
			r.WorkingCopyRecovery = &contract.WorkingCopyRecoveryStatus{Phase: "blocked"}
		case "degraded":
			r.State = contract.StateDegraded
		}
		if r.DisplayState() != RepoDisplayAttention {
			t.Fatal("pause hid required action", problem, r.DisplayState())
		}
	}
	repo.SyncPause.Draining = true
	if repo.DisplayState() == RepoDisplayPaused {
		t.Fatal("active transfer claimed fully paused")
	}
	vm.Stale = true
	if vm.CanPauseRepository(repo) {
		t.Fatal("stale mutation allowed")
	}
	vm.Stale = false
	repo.Attached = false
	if vm.CanPauseRepository(repo) {
		t.Fatal("remote repo allowed")
	}
}
