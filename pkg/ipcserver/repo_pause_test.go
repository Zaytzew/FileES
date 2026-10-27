package ipcserver

import (
	"testing"

	contract "filees/pkg/contract/v1"
)

func TestRepoPauseBoundToAttachedIdentityAndProjected(t *testing.T) {
	for _, access := range []string{contract.AccessReadOnly, contract.AccessReadWrite} {
		t.Run(access, func(t *testing.T) {
			s := New(t.TempDir() + "/daemon.sock")
			rs := s.RegisterRepoAccess("a", "svn://fixture/a", t.TempDir(), "server", access)
			other := s.RegisterRepoAccess("b", "svn://fixture/b", t.TempDir(), "server", access)
			req := contract.Request{RepoID: "a", RequestID: "pause", Command: contract.CmdRepoPause, Payload: []byte(`{"server_id":"wrong"}`)}
			if got := s.handleRepoPause(req); got.Status != contract.StatusError {
				t.Fatal("wrong server accepted", got)
			}
			req.Payload = []byte(`{"server_id":"server"}`)
			leave, err := s.syncPause.Enter(t.Context(), "a", true)
			if err != nil {
				t.Fatal(err)
			}
			if got := s.handleRepoPause(req); got.Status != contract.StatusOK {
				t.Fatal(got)
			}
			if got := rs.Snapshot().SyncPause; !got.Paused || !got.Draining {
				t.Fatal(got)
			}
			if other.Snapshot().SyncPause.Paused {
				t.Fatal("paused another WC")
			}
			leave()
			if rs.Snapshot().SyncPause.Draining {
				t.Fatal("projection stuck draining")
			}
			req.Command = contract.CmdRepoResume
			if got := s.handleRepoPause(req); got.Status != contract.StatusOK || rs.Snapshot().SyncPause.Paused {
				t.Fatal(got)
			}
			rs.mu.Lock()
			rs.attached = false
			rs.mu.Unlock()
			if got := s.handleRepoPause(req); got.Status != contract.StatusError {
				t.Fatal("detached repo accepted", got)
			}
		})
	}
}
