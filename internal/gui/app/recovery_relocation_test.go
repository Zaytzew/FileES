package app

import (
	contract "filees/pkg/contract/v1"
	"testing"
)

func TestRecoveryMoveIsAvailableWithoutHealthyCFAPI(t *testing.T) {
	vm := ViewModel{Connected: true, Capabilities: map[string]bool{contract.CapRepoRelocate: true, contract.CapRepoRelocateRecovery: true}}
	base := RepoViewModel{Attached: true, Access: "rw", LocalPath: "source", State: contract.StateDegraded, WorkingCopyRecovery: &contract.WorkingCopyRecoveryStatus{Phase: "blocked"}, AnchorRuntime: &contract.AnchorRuntimeStatus{Phase: "connecting"}}
	for _, variant := range []string{"connecting", "failed", "legacy", "hold", "revoked", "deleted", "busy", "other-error"} {
		t.Run(variant, func(t *testing.T) {
			r := base
			local := vm
			switch variant {
			case "failed":
				r.AnchorRuntime = &contract.AnchorRuntimeStatus{Phase: "failed"}
			case "legacy":
				local.Capabilities = map[string]bool{contract.CapRepoRelocate: true}
			case "hold":
				r.CommitRecoveryRequired = true
			case "revoked":
				r.State = contract.StateRevoked
			case "deleted":
				r.ServerDeleted = true
			case "busy":
				op := "operation"
				r.CurrentOp = &op
			case "other-error":
				r.WorkingCopyRecovery = nil
			}
			if got := local.CanMoveRepository(r); got != (variant == "connecting" || variant == "failed") {
				t.Fatal(variant, got)
			}
		})
	}
}
