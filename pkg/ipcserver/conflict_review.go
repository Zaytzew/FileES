package ipcserver

import (
	"context"
	"time"

	"filees/pkg/commit"
	contract "filees/pkg/contract/v1"
)

func (rs *RepoState) SetConflictReview(fn func(context.Context) (*contract.ConflictReview, error)) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.conflictReviewFn = fn
}

func (s *Server) handleConflictReview(req contract.Request) contract.Response {
	rs := s.repoByID(req.RepoID)
	if req.RepoID == "" || rs == nil {
		return protoErr(req.RequestID, "proto.repo_not_found", nil)
	}
	rs.mu.RLock()
	review := rs.conflictReviewFn
	wc, url := rs.localPath, rs.url
	allowed := rs.attached && !rs.serverDeleted && rs.purpose == "" &&
		(rs.access == contract.AccessReadOnly || rs.access == contract.AccessReadWrite)
	rs.mu.RUnlock()
	if !allowed || review == nil {
		return protoErr(req.RequestID, "proto.repo_not_found", nil)
	}
	canRename := s.canCaseRename(rs, wc, url)
	if canRename && commit.HasPendingCaseRename(wc) {
		return contract.OKResponse(req.RequestID, contract.ConflictReview{
			RepoID: req.RepoID, Conflicts: []contract.WorkingCopyConflict{},
			CaseRenameAvailable: true, CaseRenamePending: true,
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	result, err := review(ctx)
	if err != nil {
		return contract.ErrResponse(req.RequestID, "SYNC-2029", "WARN", "RETRY_LOCAL", "sync.conflict_review_unavailable", nil)
	}
	result.CaseRenameAvailable = canRename
	return contract.OKResponse(req.RequestID, result)
}

func (rs *RepoState) SetCaseRename(fn func(context.Context, contract.CaseRenameRequest, func() bool) (*contract.CaseRenameResult, error)) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.caseRenameFn = fn
}

func (s *Server) canCaseRename(rs *RepoState, wc, url string) bool {
	rs.mu.RLock()
	serverID := rs.serverID
	allowed := wc != "" && rs.localPath == wc && rs.url == url && rs.caseRenameFn != nil && rs.attached &&
		!rs.serverDeleted && !rs.sparse && rs.purpose == "" &&
		rs.access == contract.AccessReadWrite && rs.editingPolicy == ""
	rs.mu.RUnlock()
	if !allowed || s.repoByID(rs.id) != rs {
		return false
	}
	s.mu.RLock()
	a, ok := s.activations[serverID]
	s.mu.RUnlock()
	return ok && a.RealmID != "" && a.ClientRole == contract.ClientRoleNormal
}

func (s *Server) handleCaseRename(req contract.Request) contract.Response {
	var payload contract.CaseRenameRequest
	if len(req.Payload) > 16000 || contract.DecodePayload(req.Payload, &payload) != nil ||
		(payload.Action != "plan" && payload.Action != "apply" && payload.Action != "resume") {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	rs := s.repoByID(req.RepoID)
	if rs == nil {
		return protoErr(req.RequestID, "proto.repo_not_found", nil)
	}
	rs.mu.RLock()
	run, wc, url := rs.caseRenameFn, rs.localPath, rs.url
	rs.mu.RUnlock()
	admit := func() bool { return s.canCaseRename(rs, wc, url) }
	if run == nil || !admit() {
		return protoErr(req.RequestID, "proto.repo_not_found", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	result, err := run(ctx, payload, admit)
	if err != nil || result == nil {
		return contract.ErrResponse(req.RequestID, "SYNC-2030", "WARN", "RETRY_LOCAL", "sync.case_rename_unavailable", nil)
	}
	return contract.OKResponse(req.RequestID, result)
}
