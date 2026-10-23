package ipcserver

import (
	contract "filees/pkg/contract/v1"
	"testing"
)

type recoveryLifecycleStub struct {
	lifecycleStub
	calls int
}

func (s *recoveryLifecycleStub) BeginRecoveryRelocate(server, repo, target string) (contract.RepoLifecycleResult, error) {
	s.calls++
	return contract.RepoLifecycleResult{OperationID: "recovery", ServerID: server, RepoID: repo, PendingLocalPath: target}, nil
}

func TestRecoveryRelocationPayloadNeverFallsBackToOrdinary(t *testing.T) {
	for _, mode := range []string{"valid", "unsupported", "not-move"} {
		t.Run(mode, func(t *testing.T) {
			s := New("unused")
			stub := &recoveryLifecycleStub{}
			if mode == "unsupported" {
				s.SetRepositoryLifecycleService(&stub.lifecycleStub)
			} else {
				s.SetRepositoryLifecycleService(stub)
			}
			s.RegisterRepoAccess("r", "svn://example/r", "source", "s", "rw")
			resp := s.dispatch(lifecycleRequest(contract.CmdRepoRelocate, contract.RepoRelocatePayload{ServerID: "s", RepoID: "r", NewLocalPath: "target", MoveExisting: mode != "not-move", PreserveRecovery: true}))
			if (resp.Status == contract.StatusOK) != (mode == "valid") || stub.relocateCalls != 0 {
				t.Fatal(resp, stub)
			}
			if (stub.calls == 1) != (mode == "valid") {
				t.Fatal(stub.calls)
			}
		})
	}
}
