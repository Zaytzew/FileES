package ipcserver

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"filees/pkg/client"
	"filees/pkg/commit"
	contract "filees/pkg/contract/v1"
	"filees/pkg/errcat"
	"filees/pkg/talk"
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
	// Grant or attachment can change during a foreground wait. Do not
	// disclose rows from the former copy or keep its old write affordance.
	rs.mu.RLock()
	allowed = rs.localPath == wc && rs.url == url && rs.attached && !rs.serverDeleted && rs.purpose == "" &&
		(rs.access == contract.AccessReadOnly || rs.access == contract.AccessReadWrite)
	rs.mu.RUnlock()
	if !allowed || s.repoByID(req.RepoID) != rs {
		return protoErr(req.RequestID, "proto.repo_not_found", nil)
	}
	if err != nil {
		var fault errcat.Fault
		if errors.As(err, &fault) {
			switch fault.Key {
			case errcat.KeyConflictReviewBusy, errcat.KeyConflictReviewWriterUnconfirmed,
				errcat.KeyConflictReviewLocalRecovery, errcat.KeyConflictReviewNotReady, errcat.KeyConflictReviewReadInterrupted:
				return contract.ErrResponseFrom(req.RequestID, fault)
			}
		}
		talk.With("conflict-review").Warnf("repo %s: local SVN status failed: %v", req.RepoID, err)
		return contract.ErrResponseFrom(req.RequestID, errcat.New(errcat.KeyConflictReviewUnavailable, conflictReviewSVNCodes(err), err))
	}
	if result == nil || result.RepoID != req.RepoID {
		return contract.ErrResponseFrom(req.RequestID, errcat.New(errcat.KeyConflictReviewUnavailable, nil, nil))
	}
	result.CaseRenameAvailable = s.canCaseRename(rs, wc, url)
	return contract.OKResponse(req.RequestID, result)
}

func conflictReviewSVNCodes(err error) map[string]string {
	var failure *client.NativeFailure
	if !errors.As(err, &failure) {
		return nil
	}
	codes := make([]string, 0, min(5, len(failure.Entries)))
	for _, entry := range failure.Entries[:min(5, len(failure.Entries))] {
		if entry.Code > 0 {
			codes = append(codes, "E"+strconv.Itoa(entry.Code))
		}
	}
	if len(codes) == 0 {
		return nil
	}
	return map[string]string{"detail": "SVN: " + strings.Join(codes, ", ")}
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
		(payload.Action != "plan" && payload.Action != "apply" && payload.Action != "resume" &&
			payload.Action != "discover" && payload.Action != "settle_received") {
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
	if err != nil {
		talk.With("conflict-review").Warnf("repo %s: case rename %s: %v", req.RepoID, payload.Action, err)
	}
	if err != nil || result == nil {
		return contract.ErrResponse(req.RequestID, "SYNC-2030", "WARN", "RETRY_LOCAL", "sync.case_rename_unavailable", nil)
	}
	return contract.OKResponse(req.RequestID, result)
}
