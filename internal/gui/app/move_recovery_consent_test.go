package app

import (
	"testing"

	contract "filees/pkg/contract/v1"
)

func TestMovePreservesRecoveryUsesExactOfferedCapability(t *testing.T) {
	for _, tc := range []struct {
		name        string
		working     bool
		publication bool
		recoveryCap bool
		publishCap  bool
		want        bool
	}{
		{"ordinary", false, false, true, true, false},
		{"working-recovery", true, false, true, false, true},
		{"publication", false, true, false, true, true},
		{"missing-working-capability", true, false, false, true, false},
		{"missing-publication-capability", false, true, true, false, false},
		{"no-capabilities", true, true, false, false, false},
		{"both-working-offer", true, true, true, false, true},
		{"both-publication-offer", true, true, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := ViewModel{Capabilities: map[string]bool{
				contract.CapRepoRelocateRecovery:    tc.recoveryCap,
				contract.CapRepoRelocatePublication: tc.publishCap,
			}}
			repo := RepoViewModel{CommitRecoveryRequired: tc.publication}
			if tc.working {
				repo.WorkingCopyRecovery = &contract.WorkingCopyRecoveryStatus{Phase: "waiting"}
			}
			if got := vm.MovePreservesRecovery(repo); got != tc.want {
				t.Fatalf("recovery consent = %v, want %v", got, tc.want)
			}
		})
	}
}
