package ipcserver

import (
	"context"
	"errors"
	"testing"

	"filees/pkg/client"
	contract "filees/pkg/contract/v1"
	"filees/pkg/errcat"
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

func TestConflictReviewKeepsSpecificFailureOnWire(t *testing.T) {
	server := New(t.TempDir())
	repo := server.RegisterRepo("docs", "svn://example/docs", t.TempDir())
	req := contract.Request{Command: contract.CmdRepoConflictReview, RepoID: "docs", RequestID: "fixture"}
	for _, key := range []errcat.Key{errcat.KeyConflictReviewBusy, errcat.KeyConflictReviewNotReady,
		errcat.KeyConflictReviewWriterUnconfirmed, errcat.KeyConflictReviewLocalRecovery, errcat.KeyConflictReviewReadInterrupted} {
		fault := errcat.New(key, nil, errors.New("must not appear in wire details"))
		repo.SetConflictReview(func(context.Context) (*contract.ConflictReview, error) { return nil, fault })
		resp := server.dispatch(req)
		if resp.Status != contract.StatusError || resp.Error.MessageKey != string(key) ||
			resp.Error.Code != string(fault.Code) || len(resp.Error.Details) != 0 {
			t.Fatalf("lost specific cause %s: %+v", key, resp.Error)
		}
	}
	repo.SetConflictReview(func(context.Context) (*contract.ConflictReview, error) {
		return nil, &client.NativeFailure{Verb: "status",
			Entries: []client.NativeErrorEntry{{Code: 155004, Message: "private path"}}, Stderr: "private stderr"}
	})
	resp := server.dispatch(req)
	if resp.Status != contract.StatusError || resp.Error.Code != "SYNC-2029" || resp.Error.Details["detail"] != "SVN: E155004" {
		t.Fatalf("did not preserve just the SVN code: %+v", resp.Error)
	}
}

func TestConflictReviewRefusesRevokedGrantAfterWait(t *testing.T) {
	server := New(t.TempDir())
	repo := server.RegisterRepo("docs", "svn://example/docs", t.TempDir())
	repo.SetConflictReview(func(context.Context) (*contract.ConflictReview, error) {
		repo.SetProjection("svn://example/docs", "")
		return &contract.ConflictReview{RepoID: "docs", Conflicts: []contract.WorkingCopyConflict{{Path: "private.dwg"}}, Total: 1}, nil
	})
	resp := server.dispatch(contract.Request{Command: contract.CmdRepoConflictReview, RepoID: "docs", RequestID: "fixture"})
	if resp.Status != contract.StatusError || resp.Error.MessageKey != "proto.repo_not_found" || len(resp.Result) != 0 {
		t.Fatalf("returned details after grant was revoked: %+v", resp)
	}
}
