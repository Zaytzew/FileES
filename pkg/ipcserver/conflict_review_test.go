package ipcserver

import (
	"context"
	"testing"

	contract "filees/pkg/contract/v1"
)

func TestConflictReviewDispatchAndScope(t *testing.T) {
	server := New(t.TempDir())
	repo := server.RegisterRepo("docs", "svn://example/docs", t.TempDir())
	calls := 0
	repo.SetConflictReview(func(context.Context) (*contract.ConflictReview, error) {
		calls++
		return &contract.ConflictReview{RepoID: "docs", Total: 1, Conflicts: []contract.WorkingCopyConflict{{Path: "plan.dwg", Kind: "tree", CaseSibling: "PLAN.dwg"}}}, nil
	})
	req := contract.Request{Protocol: contract.Protocol, Command: contract.CmdRepoConflictReview, RepoID: "docs", RequestID: "fixture", ClientID: "fixture"}
	if resp := server.dispatch(req); resp.Status != contract.StatusOK || calls != 1 {
		t.Fatalf("read not dispatched: %+v calls=%d", resp, calls)
	}
	repo.SetProjection("svn://example/docs", "r")
	if resp := server.dispatch(req); resp.Status != contract.StatusOK || calls != 2 {
		t.Fatalf("read-only repo should permit read: %+v calls=%d", resp, calls)
	}
	repo.SetProjection("svn://example/docs", "")
	if resp := server.dispatch(req); resp.Status != contract.StatusError || calls != 2 {
		t.Fatal("missing access reached callback")
	}
	req.RepoID = "other"
	if resp := server.dispatch(req); resp.Status != contract.StatusError || calls != 2 {
		t.Fatal("other repo reached callback")
	}
}
