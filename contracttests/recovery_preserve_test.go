package contracttests

import (
	"context"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcclient"
	"filees/pkg/ipcserver"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type recoveryPreserveContractService struct{ calls int }

func (*recoveryPreserveContractService) RecoveryPreservationSupported() {}
func (s *recoveryPreserveContractService) Plan(_ context.Context, p contract.RepoAnchorPlanPayload) (contract.RepoAnchorPlan, error) {
	s.calls++
	return contract.RepoAnchorPlan{Directory: true, Files: 1, Bytes: 4, Fingerprint: strings.Repeat("ab", 32)}, nil
}
func (s *recoveryPreserveContractService) Execute(_ context.Context, p contract.RepoAnchorBatchPayload) (contract.RepoAnchorBatchResult, error) {
	s.calls++
	return contract.RepoAnchorBatchResult{State: "attached", Completed: 1, Total: 1}, nil
}
func TestRecoveryPreserveContractRequiresWholeRecoveringWritablePoint(t *testing.T) {
	sock := testSocketPath(t)
	s := ipcserver.New(sock)
	wc := t.TempDir()
	s.RegisterActivation(contract.ActivationStatus{ServerID: "server", ClientRole: contract.ClientRoleNormal})
	s.RegisterRepoAccess("repo", "svn://fixture/repo", wc, "server", "rw")
	service := &recoveryPreserveContractService{}
	s.SetAnchorBatch(service)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := ipcclient.New(sock, "preserve-contract")
	p := contract.RepoAnchorPlanPayload{ServerID: "server", RepoID: "repo", Action: "preserve", Path: "."}
	if _, err := c.AnchorPlan(t.Context(), p); err == nil || service.calls != 0 {
		t.Fatal("non-recovering folder admitted", err)
	}
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wc, ".filees", "state", "working-copy-recovery.json"), []byte("fence"), 0600); err != nil {
		t.Fatal(err)
	}
	bad := p
	bad.Path = "../other"
	if _, err := c.AnchorPlan(t.Context(), bad); err == nil || service.calls != 0 {
		t.Fatal("caller-selected paths admitted")
	}
	plan, err := c.AnchorPlan(t.Context(), p)
	if err != nil || plan.Files != 1 || service.calls != 1 {
		t.Fatal(plan, err)
	}
	if _, err := c.AnchorBatch(t.Context(), contract.RepoAnchorBatchPayload{RepoAnchorPlanPayload: p, Fingerprint: "bad"}); err == nil || service.calls != 1 {
		t.Fatal("malformed consent admitted")
	}
	result, err := c.AnchorBatch(t.Context(), contract.RepoAnchorBatchPayload{RepoAnchorPlanPayload: p, Fingerprint: plan.Fingerprint})
	if err != nil || result.Completed != 1 || service.calls != 2 {
		t.Fatal(result, err)
	}
	s.RegisterRepoAccess("repo", "svn://fixture/repo", wc, "server", "r")
	if _, err := c.AnchorPlan(t.Context(), p); err == nil || service.calls != 2 {
		t.Fatal("read-only point admitted")
	}
}
