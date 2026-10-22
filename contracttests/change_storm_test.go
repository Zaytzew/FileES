package contracttests

import (
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcclient"
	"filees/pkg/ipcserver"
	"testing"
)

func TestChangeStormStatusSurvivesIPCAndClearsWithoutChangingAuthority(t *testing.T) {
	sock := testSocketPath(t)
	s := ipcserver.New(sock)
	r := s.RegisterRepoAccess("repo", "svn://fixture/repo", t.TempDir(), "server", "rw")
	want := contract.ChangeStormStatus{Phase: "collecting", Since: "2026-10-22T12:00:00Z", Changes: 5000, PendingEvents: 1024}
	r.SetChangeStormFunc(func() *contract.ChangeStormStatus { copy := want; return &copy })
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := ipcclient.New(sock, "storm-test")
	got, err := c.RepoStatus(t.Context(), "repo")
	if err != nil || got.ChangeStorm == nil || *got.ChangeStorm != want {
		t.Fatal(got, err)
	}
	state, access := got.State, got.Access
	r.SetChangeStormFunc(nil)
	got, err = c.RepoStatus(t.Context(), "repo")
	if err != nil || got.ChangeStorm != nil || got.State != state || got.Access != access {
		t.Fatal(got, err)
	}
}
