package contracttests

import (
	"context"
	"testing"

	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcclient"
	"filees/pkg/ipcserver"
)

func TestWorkingCopyRecoveryIsIndependentOfPendingAndRevision(t *testing.T) {
	socket := testSocketPath(t)
	s := ipcserver.New(socket)
	rs := s.RegisterRepoAccess("repo", "svn://fixture/repo", t.TempDir(), "lab", "rw")
	rs.SetHeadRev(51)
	p := &contract.WorkingCopyRecoveryStatus{Phase: "decision_required", Detail: "exact local failure", Revision: 54, RetainedTotal: 1,
		Retained: []contract.WorkingCopyRetainedFile{{Path: "Camera/a.jpg", Reason: "remote_deleted"}}}
	rs.SetWorkingCopyRecovery(p)
	p.Detail = "caller changed"
	p.Retained[0].Path = "caller changed"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	c := ipcclient.New(socket, "local-recovery-contract")
	status, err := c.RepoStatus(ctx, "repo")
	if err != nil || status.WorkingCopyRecovery == nil || status.WorkingCopyRecovery.Detail != "exact local failure" || status.Pending.Added != 0 || status.HeadRevision != 51 {
		t.Fatal(status, err)
	}
	status.WorkingCopyRecovery.Detail = "receiver changed"
	if status.WorkingCopyRecovery.Retained[0].Path != "Camera/a.jpg" || status.WorkingCopyRecovery.Revision != 54 || status.WorkingCopyRecovery.RetainedTotal != 1 {
		t.Fatal(status.WorkingCopyRecovery)
	}
	status.WorkingCopyRecovery.Retained[0].Path = "receiver changed"
	snapshot := rs.Snapshot()
	snapshot.WorkingCopyRecovery.Retained[0].Path = "snapshot changed"
	if rs.Snapshot().WorkingCopyRecovery.Retained[0].Path != "Camera/a.jpg" {
		t.Fatal("aliased retained inventory")
	}
	if rs.Snapshot().WorkingCopyRecovery.Detail != "exact local failure" {
		t.Fatal("snapshot aliased live status")
	}
	rs.SetWorkingCopyRecovery(nil)
	status, err = c.RepoStatus(ctx, "repo")
	if err != nil || status.WorkingCopyRecovery != nil {
		t.Fatal(status, err)
	}
}
