package ipcserver

import (
	"context"
	"time"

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
	allowed := rs.attached && !rs.serverDeleted && rs.purpose == "" &&
		(rs.access == contract.AccessReadOnly || rs.access == contract.AccessReadWrite)
	rs.mu.RUnlock()
	if !allowed || review == nil {
		return protoErr(req.RequestID, "proto.repo_not_found", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	result, err := review(ctx)
	if err != nil {
		return contract.ErrResponse(req.RequestID, "SYNC-2029", "WARN", "RETRY_LOCAL", "sync.conflict_review_unavailable", nil)
	}
	return contract.OKResponse(req.RequestID, result)
}
