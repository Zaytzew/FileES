package ipcserver

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"filees/pkg/activity"
	contract "filees/pkg/contract/v1"
	control "filees/pkg/control/v1"
	"filees/pkg/errcat"
	"filees/pkg/passport"
	"filees/pkg/realmbranding"
	"filees/pkg/runtime"
	"filees/pkg/shout"
	"filees/pkg/talk"
)

// dispatch routes a validated request to the appropriate handler.
// Unknown commands return a structured error; the connection is not closed.
func (s *Server) dispatch(req contract.Request) contract.Response {
	release, admissionErr := s.admitRequest(req.Command)
	if admissionErr != nil {
		return contract.ErrResponseFrom(req.RequestID, errcat.New("system.quiescing", nil, admissionErr))
	}
	defer release()
	return s.dispatchAdmitted(req)
}

// dispatchAdmitted requires the caller to hold request admission.
func (s *Server) dispatchAdmitted(req contract.Request) contract.Response {
	switch req.Command {
	case contract.CmdSystemHello:
		return s.handleHello(req)
	case contract.CmdGalleryContext:
		return contract.OKResponse(req.RequestID, s.galleryContext())
	case contract.CmdSystemStatus:
		return s.handleSystemStatus(req)
	case contract.CmdVirtualFolders:
		return s.handleVirtualFolders(req)
	case contract.CmdWCConversion:
		return s.handleWCConversion(req)
	case contract.CmdRepoExplorerShortcut:
		return s.handleExplorerShortcut(req)
	case contract.CmdSystemRestart:
		return s.handleSystemLifecycle(req, true)
	case contract.CmdSystemShutdown:
		return s.handleSystemLifecycle(req, false)
	case contract.CmdUpdateStatus:
		return s.handleUpdateStatus(req)
	case contract.CmdUpdatePlan:
		return s.handleUpdatePlan(req)
	case contract.CmdUpdateApply:
		return s.handleUpdateApply(req)
	case contract.CmdMessagesCatalog:
		return s.handleMessagesCatalog(req)
	case contract.CmdActivationBegin:
		return s.handleActivationBegin(req)
	case contract.CmdActivationFinish:
		return s.handleActivationFinish(req)
	case contract.CmdActivationPending:
		return s.handleActivationPending(req)
	case contract.CmdActivationResume:
		return s.handleActivationResume(req)
	case contract.CmdRealmAliasClaim:
		return s.handleRealmAliasClaim(req)
	case contract.CmdRealmGrantRecipients:
		return s.handleRealmGrantRecipients(req)
	case contract.CmdRealmSetVisibility:
		return s.handleRealmSetVisibility(req)
	case contract.CmdGUIBlobGet:
		return s.handleGUIBlob(req, false)
	case contract.CmdGUIBlobSet:
		return s.handleGUIBlob(req, true)
	case contract.CmdRealmPublicBrandingGet:
		return s.handleRealmPublicBranding(req, false)
	case contract.CmdRealmPublicBrandingSet:
		return s.handleRealmPublicBranding(req, true)
	case contract.CmdServerDetach:
		return s.handleServerDetach(req)
	case contract.CmdServerForceDrop:
		return s.handleServerForceDrop(req)
	case contract.CmdServerSetSessionTimeout:
		return s.handleServerSetSessionTimeout(req)
	case contract.CmdRealmRemoveBegin:
		return s.handleRealmRemoveBegin(req)
	case contract.CmdRealmRemoveConfirm:
		return s.handleRealmRemoveConfirm(req)
	case contract.CmdRecoveryDownload:
		return s.handleRecoveryDownload(req)
	case contract.CmdMobilePairingBegin:
		return s.handleMobilePairingBegin(req)
	case contract.CmdRepoList:
		return s.handleRepoList(req)
	case contract.CmdRepoStatus:
		return s.handleRepoStatus(req)
	case contract.CmdRepoActivity:
		return s.handleRepoActivity(req)
	case contract.CmdRepoCreateRequest:
		return s.handleRepoCreateRequest(req)
	case contract.CmdRepoAttachIntent:
		return s.handleRepoAttachIntent(req)
	case contract.CmdRepoAttachApprove:
		return s.handleRepoAttachApprove(req)
	case contract.CmdRepoRelocate:
		return s.handleRepoRelocate(req)
	case contract.CmdRepoLocate:
		return s.handleRepoLocate(req)
	case contract.CmdRepoRenameUnportable:
		return s.handleRepoRenameUnportable(req)
	case contract.CmdRepoLoadDump:
		return s.handleRepoLoadDump(req)
	case contract.CmdRepoGrantAccess:
		return s.handleRepoGrantAccess(req, false)
	case contract.CmdRepoRevokeAccess:
		return s.handleRepoGrantAccess(req, true)
	case contract.CmdRepoSetEditingPolicy:
		return s.handleRepoSetEditingPolicy(req)
	case contract.CmdRepoPublicShareList:
		return s.handlePublicShare(req, "list")
	case contract.CmdRepoPublicShareCreate:
		return s.handlePublicShare(req, "create")
	case contract.CmdRepoPublicShareUpdate:
		return s.handlePublicShare(req, "update")
	case contract.CmdRepoPublicShareRevoke:
		return s.handlePublicShare(req, "revoke")
	case contract.CmdRepoPublicShareDelete:
		return s.handlePublicShare(req, "delete")
	case contract.CmdRepoPublicShareListAll:
		return s.handlePublicShareListAll(req)
	case contract.CmdRepoUploadChannelList:
		return s.handleUploadChannel(req, "list")
	case contract.CmdRepoUploadChannelCreate:
		return s.handleUploadChannel(req, "create")
	case contract.CmdRepoUploadChannelUpdate:
		return s.handleUploadChannel(req, "update")
	case contract.CmdRepoUploadChannelRevoke:
		return s.handleUploadChannel(req, "revoke")
	case contract.CmdRepoUploadChannelDelete:
		return s.handleUploadChannel(req, "delete")
	case contract.CmdRepoShelfList:
		return s.handleShelfList(req)
	case contract.CmdRepoShelfFetch:
		return s.handleShelfFetch(req)
	case contract.CmdRepoHistoryResolve:
		return s.handleHistoryResolve(req)
	case contract.CmdRepoHistoryCommits:
		return s.handleHistoryCommits(req)
	case contract.CmdRepoHistoryChanges:
		return s.handleHistoryChanges(req)
	case contract.CmdRepoHistoryList:
		return s.handleHistoryList(req)
	case contract.CmdRepoHeadList:
		return s.handleHeadList(req)
	case contract.CmdRepoHeadCat:
		return s.handleHeadCat(req)
	case contract.CmdRepoHeadMaterialize:
		return s.handleHeadMaterialize(req)
	case contract.CmdRepoHeadFill:
		return s.handleHeadFill(req)
	case contract.CmdRepoAnchorCreate:
		return s.handleAnchorCreate(req)
	case contract.CmdRepoAnchorRelease:
		return s.handleAnchorRelease(req)
	case contract.CmdRepoAnchorPlan:
		return s.handleAnchorBatch(req, false)
	case contract.CmdRepoAnchorBatch:
		return s.handleAnchorBatch(req, true)
	case contract.CmdRepoAnchorReleaseQueue:
		return s.handleAnchorQueue(req, true)
	case contract.CmdRepoAnchorReleaseQueueStatus:
		return s.handleAnchorQueue(req, false)
	case contract.CmdRepoAnchorMovePlan, contract.CmdRepoAnchorMove, contract.CmdRepoAnchorMoveRecover:
		return s.handleAnchorMove(req)
	case contract.CmdRepoAnchorConsent:
		return s.handleAnchorConsent(req)
	case contract.CmdRepoHistoryFetch:
		return s.handleHistoryFetch(req)
	case contract.CmdRepoHistoryDensity:
		return s.handleHistoryDensity(req)
	case contract.CmdRepoHistoryOperation, contract.CmdRepoHistoryConfirm, contract.CmdRepoHistoryCancel:
		return s.handleHistoryOperation(req)
	case contract.CmdRepoQuarantineList:
		return s.handleQuarantine(req, "list")
	case contract.CmdRepoQuarantineHide:
		return s.handleQuarantine(req, "hide")
	case contract.CmdRepoQuarantineFetch:
		return s.handleQuarantine(req, "fetch")
	case contract.CmdRepoDetach:
		return s.handleRepoDetach(req, false)
	case contract.CmdRepoDelete:
		return s.handleRepoDetach(req, true)
	case contract.CmdRepoRecoveryDismiss:
		return s.handleRepoRecoveryDismiss(req)
	case contract.CmdRepoLifecycleStatus:
		return s.handleRepoLifecycleStatus(req)
	case contract.CmdRepoLifecycleRepair:
		return s.handleRepoLifecycleRepair(req)
	case contract.CmdErrorList:
		return s.handleErrorList(req)
	case contract.CmdRepoLock:
		return s.handleRepoLockUnlock(req, true)
	case contract.CmdRepoUnlock:
		return s.handleRepoLockUnlock(req, false)
	case contract.CmdRepoReservationList:
		return s.handleRepoReservationList(req)
	case contract.CmdRepoReservationRelease:
		return s.handleRepoReservationRelease(req)
	case contract.CmdLockReleaseRequest:
		return s.handleLockReleaseRequest(req)
	case contract.CmdLockReleaseDismiss:
		return s.handleLockReleaseDecision(req, false)
	case contract.CmdLockReleaseAccept:
		return s.handleLockReleaseDecision(req, true)
	case contract.CmdSyncPause:
		return s.handleSyncPause(req)
	case contract.CmdRepoPause, contract.CmdRepoResume:
		return s.handleRepoPause(req)
	case contract.CmdShoutDraft:
		return s.handleShoutDraft(req)
	case contract.CmdRepoPublish:
		return s.handleRepoPublish(req)
	case contract.CmdRepoIntentPlan, contract.CmdRepoIntentApply:
		return s.handleRepoIntent(req)
	case contract.CmdRepoConflictReview:
		return s.handleConflictReview(req)
	case contract.CmdRepoCaseRename:
		return s.handleCaseRename(req)
	case contract.CmdRepoCommitRecoveryPlan, contract.CmdRepoCommitRecoveryApply:
		return s.handleRepoCommitRecovery(req)
	case contract.CmdNoticeList:
		return s.handleNoticeList(req)
	case contract.CmdNoticeAck:
		return s.handleNoticeAck(req)
	case contract.CmdWhaleList, contract.CmdWhaleGet, contract.CmdWhalePutBegin, contract.CmdWhaleGetBegin, contract.CmdWhaleGetConfirm, contract.CmdWhaleRetry, contract.CmdWhaleCancel:
		return s.handleWhale(req)
	default:
		return contract.ErrResponse(req.RequestID,
			"PROTO-0003", "ERROR", "NONE", "proto.unknown_command",
			map[string]string{"command": req.Command})
	}
}

func (s *Server) handleRepoRecoveryDismiss(req contract.Request) contract.Response {
	service := s.repositoryLifecycleService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REPO-0001", "ERROR", "RETRY", "repo.lifecycle_unavailable", nil)
	}
	var payload contract.RepoRecoveryDismissPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.OperationID) == "" || strings.TrimSpace(payload.ServerID) == "" || strings.TrimSpace(payload.RepoID) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	rs := s.repoByID(payload.RepoID)
	if rs == nil || rs.ServerID() != payload.ServerID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	summary := rs.Summary()
	if !summary.ServerDeleted || !summary.RecoveryAvailable || summary.RecoveryOperationID != payload.OperationID {
		return contract.ErrResponse(req.RequestID, "REPO-2017", "ERROR", "NONE", "repo.recovery_dismiss_unavailable", nil)
	}
	result, err := service.DismissRecovery(payload.ServerID, payload.RepoID, payload.OperationID)
	if err != nil {
		return contract.ErrResponse(req.RequestID, "REPO-2018", "ERROR", "REQUIRE_ACTION", "repo.recovery_dismiss_failed", map[string]string{"detail": err.Error()})
	}
	s.dismissDeletedProjection(payload.ServerID, payload.RepoID, false)
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleWhale(req contract.Request) contract.Response {
	service := s.whaleService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "WHALE-1001", "ERROR", "RETRY_BACKOFF", "whale.operation_failed", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var result any
	var err error
	switch req.Command {
	case contract.CmdWhaleList:
		var operations []contract.WhaleOperation
		operations, err = service.List(ctx)
		if operations == nil {
			operations = []contract.WhaleOperation{}
		}
		result = contract.WhaleListResult{Operations: operations}
	case contract.CmdWhaleGet:
		var payload contract.WhaleOperationPayload
		if contract.DecodePayload(req.Payload, &payload) != nil || strings.TrimSpace(payload.OperationID) == "" {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		result, err = service.Get(ctx, payload.OperationID)
	case contract.CmdWhalePutBegin:
		var payload contract.WhalePutBeginPayload
		if contract.DecodePayload(req.Payload, &payload) != nil || !s.whaleRepoMatches(payload.ServerID, payload.RepoID) || !filepath.IsAbs(payload.SourcePath) {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		result, err = service.BeginPut(ctx, payload)
	case contract.CmdWhaleGetBegin:
		var payload contract.WhaleGetBeginPayload
		if contract.DecodePayload(req.Payload, &payload) != nil || !s.whaleRepoMatches(payload.ServerID, payload.RepoID) || !filepath.IsAbs(payload.DestinationPath) {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		result, err = service.BeginGet(ctx, payload)
	case contract.CmdWhaleGetConfirm, contract.CmdWhaleRetry:
		var payload contract.WhaleOperationPayload
		if contract.DecodePayload(req.Payload, &payload) != nil || strings.TrimSpace(payload.OperationID) == "" {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		if req.Command == contract.CmdWhaleGetConfirm {
			result, err = service.ConfirmGet(ctx, payload.OperationID)
		} else {
			result, err = service.Retry(ctx, payload.OperationID)
		}
	case contract.CmdWhaleCancel:
		var payload contract.WhaleCancelPayload
		if contract.DecodePayload(req.Payload, &payload) != nil || strings.TrimSpace(payload.OperationID) == "" {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		result, err = service.Cancel(ctx, payload.OperationID, payload.RemovePayload)
	}
	if err != nil {
		return contract.ErrResponse(req.RequestID, "WHALE-1001", "ERROR", "REQUIRE_ACTION", "whale.operation_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) whaleRepoMatches(serverID, repoID string) bool {
	repo := s.repoByID(repoID)
	return repo != nil && repo.ServerID() == serverID
}

func (s *Server) handleRecoveryDownload(req contract.Request) contract.Response {
	service := s.realmRemovalService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "RECOVERY-0001", "ERROR", "NONE", "recovery.unavailable", nil)
	}
	var payload contract.RecoveryDownloadPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.OperationID) == "" || !filepath.IsAbs(payload.OutputRoot) {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	result, err := service.Download(ctx, payload)
	if err != nil {
		// The cause used to be dropped here: not logged, and nil details on
		// the envelope. The user got "Pobranie archiwum nie powiodlo sie"
		// while the daemon log, the error journal and the lifecycle record
		// all stayed empty, so the failure could not be diagnosed at all -
		// twice it sent an investigation to the server, which was healthy.
		s.lg.Warnf("RECOVERY-1001 recovery.download_failed (operation=%s): %v", payload.OperationID, err)
		return contract.ErrResponse(req.RequestID, "RECOVERY-1001", "ERROR", "REQUIRE_ACTION", "recovery.download_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleRealmRemoveBegin(req contract.Request) contract.Response {
	service := s.realmRemovalService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REALM-0001", "ERROR", "NONE", "realm.remove_unavailable", nil)
	}
	var payload contract.RealmRemoveBeginPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" || strings.TrimSpace(payload.NotificationEmail) == "" || !filepath.IsAbs(payload.RecoveryDirectory) {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	activation, active := s.activations[payload.ServerID]
	s.mu.RUnlock()
	if !active || activation.RealmID == "" {
		return contract.ErrResponse(req.RequestID, "SERVER-0002", "ERROR", "NONE", "server.not_activated", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result, err := service.Begin(ctx, payload.ServerID, activation.RealmID, payload)
	if err != nil {
		return remoteActionError(req.RequestID, "REALM-1001", "realm.remove_begin_failed", err)
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleRealmRemoveConfirm(req contract.Request) contract.Response {
	defer clear(req.Payload)
	service := s.realmRemovalService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REALM-0001", "ERROR", "NONE", "realm.remove_unavailable", nil)
	}
	var payload contract.RealmRemoveConfirmPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" || strings.TrimSpace(payload.OperationID) == "" || len(payload.OTP) == 0 {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	defer clear(payload.OTP)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	result, err := service.Confirm(ctx, payload)
	if err != nil {
		return remoteActionError(req.RequestID, "REALM-1002", "realm.remove_confirm_failed", err)
	}
	s.RemoveServer(payload.ServerID)
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleServerDetach(req contract.Request) contract.Response {
	service := s.serverDetachService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "SERVER-0001", "ERROR", "NONE", "server.detach_unavailable", nil)
	}
	var payload contract.ServerDetachPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	_, active := s.activations[payload.ServerID]
	s.mu.RUnlock()
	if !active {
		return contract.ErrResponse(req.RequestID, "SERVER-0002", "ERROR", "NONE", "server.not_activated", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	if err := service.Detach(ctx, payload.ServerID); err != nil {
		return remoteActionError(req.RequestID, "SERVER-1001", "server.detach_failed", err)
	}
	s.RemoveServer(payload.ServerID)
	return contract.OKResponse(req.RequestID, contract.ServerDetachResult{ServerID: payload.ServerID})
}

// handleServerForceDrop never reports the server unreachable: not reaching it
// is the reason this exists. Its failures are local (a folder that could not
// be detached, the profile that could not be removed).
func (s *Server) handleServerForceDrop(req contract.Request) contract.Response {
	service, ok := s.serverDetachService().(ServerForceDropService)
	if !ok || service == nil {
		return contract.ErrResponse(req.RequestID, "SERVER-0001", "ERROR", "NONE", "server.force_drop_unavailable", nil)
	}
	var payload contract.ServerForceDropPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	_, active := s.activations[payload.ServerID]
	s.mu.RUnlock()
	if !active {
		return contract.ErrResponse(req.RequestID, "SERVER-0002", "ERROR", "NONE", "server.not_activated", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	if err := service.ForceDrop(ctx, payload.ServerID); err != nil {
		return contract.ErrResponse(req.RequestID, "SERVER-1005", "ERROR", "REQUIRE_ACTION", "server.force_drop_failed", map[string]string{"detail": err.Error()})
	}
	s.RemoveServer(payload.ServerID)
	return contract.OKResponse(req.RequestID, contract.ServerForceDropResult{ServerID: payload.ServerID})
}

func (s *Server) handleServerSetSessionTimeout(req contract.Request) contract.Response {
	service := s.sessionTimeoutService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "SERVER-0003", "ERROR", "RETRY", "server.session_timeout_unavailable", nil)
	}
	var payload contract.ServerSetSessionTimeoutPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	activation, active := s.activations[payload.ServerID]
	s.mu.RUnlock()
	if !active {
		return contract.ErrResponse(req.RequestID, "SERVER-0002", "ERROR", "NONE", "server.not_activated", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	minutes, err := service.SetSessionTimeout(ctx, payload.ServerID, payload.Minutes)
	if err != nil {
		if strings.Contains(err.Error(), "session timeout must be") {
			return contract.ErrResponse(req.RequestID, "SERVER-1002", "ERROR", "REQUIRE_ACTION", "server.session_timeout_invalid", nil)
		}
		talk.With("session-timeout:"+payload.ServerID).Warnf("save failed: %v", err)
		return contract.ErrResponse(req.RequestID, "SERVER-1003", "ERROR", "REQUIRE_ACTION", "server.session_timeout_failed", map[string]string{"detail": err.Error()})
	}
	activation.SessionTimeoutMin = minutes
	s.RegisterActivation(activation)
	return contract.OKResponse(req.RequestID, contract.ServerSetSessionTimeoutResult{ServerID: payload.ServerID, Minutes: minutes})
}

func (s *Server) handleRepoReservationList(req contract.Request) contract.Response {
	var payload contract.RepoReservationListPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	repos := make([]*RepoState, 0, len(s.repos))
	for _, repo := range s.repos {
		if repo.ServerID() == payload.ServerID {
			repos = append(repos, repo)
		}
	}
	s.mu.RUnlock()
	if len(repos) == 0 {
		s.mu.RLock()
		_, activated := s.activations[payload.ServerID]
		s.mu.RUnlock()
		if !activated {
			return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
		}
		return contract.OKResponse(req.RequestID, contract.RepoReservationListResult{ServerID: payload.ServerID})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	result := contract.RepoReservationListResult{ServerID: payload.ServerID}
	for _, repo := range repos {
		repoID := repo.Summary().ID
		snap, err := repo.ListReservations(ctx)
		if err != nil {
			// A hard error from the wired source itself (transport/protocol
			// failure) is reported as this one repository's Unknown, never
			// as a whole-response failure that would hide healthy repos on
			// the same server — see
			// implementation notes (not distributed) §1.3a and
			// §1.4 (one bad repo must not blank the rest).
			fault := errcat.Of("LOCK-2101", "reservation.list_failed",
				map[string]string{"repo_id": repoID, "detail": err.Error()}, err)
			s.lg.Warnf("%s %s (server=%s repo=%s): %v", fault.Code, fault.Key, payload.ServerID, repoID, err)
			result.Sources = append(result.Sources, contract.ReservationSource{RepoID: repoID, State: contract.ReservationSourceUnknown})
			continue
		}
		if snap.NotActive {
			continue
		}
		if snap.Unknown {
			result.Sources = append(result.Sources, contract.ReservationSource{RepoID: repoID, State: contract.ReservationSourceUnknown})
			continue
		}
		result.Reservations = append(result.Reservations, snap.Reservations...)
		state := contract.ReservationSourceFresh
		if snap.Detached {
			// Before Offline, because a detached client is also unreachable in
			// every practical sense and would otherwise be reported as merely
			// out of touch - which is the misreading this exists to prevent.
			state = contract.ReservationSourceDetached
		} else if snap.Offline {
			state = contract.ReservationSourceOffline
		} else if snap.Stale {
			state = contract.ReservationSourceStale
			fault := errcat.Of("LOCK-2104", "reservation.projection_stale",
				map[string]string{"server_id": payload.ServerID, "repo_id": repoID, "detail": "replaying last confirmed projection"}, nil)
			s.lg.Warnf("%s %s (server=%s repo=%s generation=%s)", fault.Code, fault.Key, payload.ServerID, repoID, snap.Generation)
		}
		result.Sources = append(result.Sources, contract.ReservationSource{RepoID: repoID, State: state, AsOf: snap.AsOf, Generation: snap.Generation})
	}
	ownerIDs := make([]string, 0, len(result.Reservations))
	seenOwners := make(map[string]struct{}, len(result.Reservations))
	for _, row := range result.Reservations {
		if row.OwnerID == "" {
			continue
		}
		if _, seen := seenOwners[row.OwnerID]; !seen {
			seenOwners[row.OwnerID] = struct{}{}
			ownerIDs = append(ownerIDs, row.OwnerID)
		}
	}
	labels := map[string]string{}
	if resolver := s.ownerLabelResolver(); resolver != nil && len(ownerIDs) > 0 {
		// Owner labels improve presentation only; an unavailable control
		// worker must not hide otherwise authoritative reservation rows.
		if resolved, err := resolver.Resolve(ctx, payload.ServerID, ownerIDs); err == nil {
			labels = resolved
		}
	}
	for i := range result.Reservations {
		result.Reservations[i].OwnerLabel = labels[result.Reservations[i].OwnerID]
		result.Reservations[i].OwnerID = ""
	}
	sort.Slice(result.Reservations, func(i, j int) bool {
		left, right := result.Reservations[i], result.Reservations[j]
		if left.WorkingCopy != right.WorkingCopy {
			return left.WorkingCopy < right.WorkingCopy
		}
		if left.Path != right.Path {
			return left.Path < right.Path
		}
		return left.RepoID < right.RepoID
	})
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleRealmAliasClaim(req contract.Request) contract.Response {
	service := s.realmAliasService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REALM-0001", "ERROR", "RETRY", "realm.alias_unavailable", nil)
	}
	var payload contract.RealmAliasClaimPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" || strings.TrimSpace(payload.Alias) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	activation, ok := s.activations[payload.ServerID]
	s.mu.RUnlock()
	if !ok {
		return contract.ErrResponse(req.RequestID, "REALM-0002", "ERROR", "NONE", "realm.not_activated", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	alias, err := service.Claim(ctx, payload.ServerID, payload.Alias)
	if err != nil {
		// Keep the local IPC equally non-enumerating: callers are never told
		// whether a candidate exists or merely violates server policy.
		talk.With("realm-alias:"+payload.ServerID).Warnf("claim failed: %v", err)
		return contract.ErrResponse(req.RequestID, "REALM-1001", "ERROR", "REQUIRE_ACTION", "realm.alias_rejected", nil)
	}
	activation.RealmAlias = alias
	s.RegisterActivation(activation)
	return contract.OKResponse(req.RequestID, contract.RealmAliasClaimResult{Alias: alias})
}

func (s *Server) handleRealmGrantRecipients(req contract.Request) contract.Response {
	service := s.realmGrantService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "GRANT-0001", "ERROR", "RETRY", "realm.grants_unavailable", nil)
	}
	var payload contract.RealmGrantRecipientsPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	activation, ok := s.activations[payload.ServerID]
	s.mu.RUnlock()
	if !ok || activation.ClientRole == contract.ClientRoleReadOnly || !activation.CanCreateRepositories {
		return contract.ErrResponse(req.RequestID, "GRANT-2001", "ERROR", "NONE", "realm.grants_forbidden", nil)
	}
	if payload.RepoID != "" {
		repo := s.repoByID(payload.RepoID)
		if repo == nil || repo.ServerID() != payload.ServerID {
			return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
		}
		if activation.RealmID == "" || repo.Summary().OwnerRealmID != activation.RealmID {
			return contract.ErrResponse(req.RequestID, "GRANT-2001", "ERROR", "NONE", "realm.grants_forbidden", nil)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	recipients, err := service.ListRecipients(ctx, payload.ServerID, payload.RepoID)
	if err != nil {
		talk.With("realm-grants:"+payload.ServerID).Warnf("recipient listing failed: %v", err)
		return contract.ErrResponse(req.RequestID, "GRANT-1001", "ERROR", "RETRY", "realm.grant_recipients_unavailable", nil)
	}
	return contract.OKResponse(req.RequestID, contract.RealmGrantRecipientsResult{Recipients: recipients})
}

func (s *Server) handleRealmSetVisibility(req contract.Request) contract.Response {
	service := s.realmGrantService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "GRANT-0001", "ERROR", "RETRY", "realm.grants_unavailable", nil)
	}
	var payload contract.RealmSetVisibilityPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" || (payload.Visibility != "hidden" && payload.Visibility != "listed") {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	_, ok := s.activations[payload.ServerID]
	s.mu.RUnlock()
	if !ok {
		return contract.ErrResponse(req.RequestID, "REALM-0002", "ERROR", "NONE", "realm.not_activated", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	visibility, err := service.SetVisibility(ctx, payload.ServerID, payload.Visibility)
	if err != nil {
		talk.With("realm-grants:"+payload.ServerID).Warnf("directory visibility failed: %v", err)
		return contract.ErrResponse(req.RequestID, "GRANT-1003", "ERROR", "REQUIRE_ACTION", "realm.visibility_rejected", nil)
	}
	return contract.OKResponse(req.RequestID, contract.RealmSetVisibilityResult{Visibility: visibility})
}

func (s *Server) handleRealmPublicBranding(req contract.Request, set bool) contract.Response {
	service := s.realmPublicBrandingService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "BRANDING-0001", "ERROR", "RETRY", "realm.branding_unavailable", nil)
	}
	var (
		serverID string
		branding realmbranding.Branding
	)
	if set {
		var payload contract.RealmPublicBrandingSetPayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, branding = strings.TrimSpace(payload.ServerID), payload.Branding
		if normalized, err := realmbranding.Normalize(branding); err != nil || normalized != branding {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
	} else {
		var payload contract.RealmPublicBrandingGetPayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID = strings.TrimSpace(payload.ServerID)
	}
	if serverID == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	activation, ok := s.activations[serverID]
	s.mu.RUnlock()
	if !ok || activation.ClientRole == contract.ClientRoleReadOnly || !activation.CanCreateRepositories {
		return contract.ErrResponse(req.RequestID, "BRANDING-2001", "ERROR", "NONE", "realm.branding_forbidden", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var err error
	if set {
		branding, err = service.SetPublicBranding(ctx, serverID, branding)
	} else {
		branding, err = service.GetPublicBranding(ctx, serverID)
	}
	if err != nil {
		talk.With("realm-branding:"+serverID).Warnf("public branding failed: %v", err)
		return contract.ErrResponse(req.RequestID, "BRANDING-1001", "ERROR", "REQUIRE_ACTION", "realm.branding_rejected", nil)
	}
	return contract.OKResponse(req.RequestID, contract.RealmPublicBrandingResult{Branding: branding})
}

// handleRepoSetEditingPolicy forwards an owner's policy change to the server.
// The local checks here are a fast, honest refusal for cases the client can
// already see are hopeless - read-only role, or a repository this realm does
// not own. They are not the security boundary: the worker re-derives ownership
// from the authenticated session, so a client that lies still gets refused.
func (s *Server) handleRepoSetEditingPolicy(req contract.Request) contract.Response {
	service := s.editingPolicyService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "POLICY-0001", "ERROR", "RETRY", "repo.editing_policy_unavailable", nil)
	}
	var payload contract.RepoSetEditingPolicyPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	serverID, repoID := strings.TrimSpace(payload.ServerID), strings.TrimSpace(payload.RepoID)
	if serverID == "" || repoID == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	if payload.Policy != "" && payload.Policy != "free" && payload.Policy != "lock_required" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	rs := s.repoByID(repoID)
	if rs == nil || rs.ServerID() != serverID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	s.mu.RLock()
	activation, ok := s.activations[serverID]
	s.mu.RUnlock()
	if !ok || activation.ClientRole == contract.ClientRoleReadOnly || activation.RealmID == "" || rs.Summary().OwnerRealmID != activation.RealmID {
		return contract.ErrResponse(req.RequestID, "POLICY-2001", "ERROR", "NONE", "repo.editing_policy_forbidden", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	policy, err := service.SetEditingPolicy(ctx, serverID, repoID, payload.Policy)
	if err != nil {
		talk.With("editing-policy:"+serverID).Warnf("policy change failed: %v", err)
		return contract.ErrResponse(req.RequestID, "POLICY-2002", "ERROR", "RETRY", "repo.editing_policy_failed", nil)
	}
	return contract.OKResponse(req.RequestID, contract.RepoSetEditingPolicyResult{RepoID: repoID, Policy: policy})
}

func (s *Server) handleRepoGrantAccess(req contract.Request, revoke bool) contract.Response {
	service := s.realmGrantService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "GRANT-0001", "ERROR", "RETRY", "realm.grants_unavailable", nil)
	}
	var serverID, repoID, recipientRealmID, access string
	if revoke {
		var payload contract.RepoRevokeAccessPayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, repoID, recipientRealmID = payload.ServerID, payload.RepoID, payload.RecipientRealmID
	} else {
		var payload contract.RepoGrantAccessPayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, repoID, recipientRealmID, access = payload.ServerID, payload.RepoID, payload.RecipientRealmID, payload.Access
	}
	if strings.TrimSpace(serverID) == "" || strings.TrimSpace(repoID) == "" || strings.TrimSpace(recipientRealmID) == "" || (!revoke && access != contract.AccessReadOnly && access != contract.AccessReadWrite) {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	rs := s.repoByID(repoID)
	if rs == nil || rs.ServerID() != serverID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	s.mu.RLock()
	activation, ok := s.activations[serverID]
	s.mu.RUnlock()
	if !ok || activation.ClientRole == contract.ClientRoleReadOnly || !activation.CanCreateRepositories || activation.RealmID == "" || rs.Summary().OwnerRealmID != activation.RealmID || recipientRealmID == activation.RealmID {
		return contract.ErrResponse(req.RequestID, "GRANT-2001", "ERROR", "NONE", "realm.grants_forbidden", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var (
		result contract.RealmGrantResult
		err    error
	)
	if revoke {
		result, err = service.Revoke(ctx, serverID, repoID, recipientRealmID)
	} else {
		result, err = service.Grant(ctx, serverID, repoID, recipientRealmID, access)
	}
	if err != nil {
		talk.With("realm-grants:"+serverID).Warnf("grant mutation failed: %v", err)
		return contract.ErrResponse(req.RequestID, "GRANT-1002", "ERROR", "REQUIRE_ACTION", "realm.grant_rejected", nil)
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handlePublicShare(req contract.Request, action string) contract.Response {
	service := s.publicShareService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "SHARE-0001", "ERROR", "RETRY", "public_share.unavailable", nil)
	}
	var serverID, repoID, channelID string
	var declaration contract.PublicShareDeclaration
	keepPassword := false
	switch action {
	case "list":
		var payload contract.PublicShareListPayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, repoID = payload.ServerID, payload.RepoID
	case "create":
		var payload contract.PublicShareCreatePayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, repoID, declaration = payload.ServerID, payload.RepoID, payload.PublicShareDeclaration
	case "update":
		var payload contract.PublicShareUpdatePayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, repoID, channelID, declaration, keepPassword = payload.ServerID, payload.RepoID, payload.ChannelID, payload.PublicShareDeclaration, payload.KeepPassword
	case "revoke", "delete":
		var payload contract.PublicShareChannelPayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, repoID, channelID = payload.ServerID, payload.RepoID, payload.ChannelID
	default:
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	if strings.TrimSpace(serverID) == "" || strings.TrimSpace(repoID) == "" || (req.RepoID != "" && req.RepoID != repoID) || ((action == "update" || action == "revoke" || action == "delete") && strings.TrimSpace(channelID) == "") {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	if (action == "create" || action == "update") && declaration.RepoID != repoID {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	repo := s.repoByID(repoID)
	if repo == nil || repo.ServerID() != serverID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	s.mu.RLock()
	activation, ok := s.activations[serverID]
	s.mu.RUnlock()
	if !ok || activation.ClientRole == contract.ClientRoleReadOnly || !activation.CanCreateRepositories || activation.RealmID == "" || repo.Summary().OwnerRealmID != activation.RealmID {
		return contract.ErrResponse(req.RequestID, "SHARE-2001", "ERROR", "NONE", "public_share.forbidden", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if action == "list" {
		var listed contract.PublicShareListResult
		var err error
		if capable, ok := service.(interface {
			ListPublicSharesWithInvitations(context.Context, string, string) (contract.PublicShareListResult, error)
		}); ok {
			listed, err = capable.ListPublicSharesWithInvitations(ctx, serverID, repoID)
		} else {
			listed.Shares, err = service.ListPublicShares(ctx, serverID, repoID)
		}
		if err != nil {
			talk.With("public-shares:"+serverID).Warnf("channel listing failed: %v", err)
			if errors.Is(err, control.ErrResultTooLarge) {
				return contract.ErrResponse(req.RequestID, "SHARE-1004", "ERROR", "REQUIRE_ACTION", "public_share.result_too_large", nil)
			}
			return contract.ErrResponse(req.RequestID, "SHARE-1001", "ERROR", "RETRY", "public_share.list_failed", nil)
		}
		return contract.OKResponse(req.RequestID, listed)
	}
	var (
		result contract.PublicShareResult
		err    error
	)
	switch action {
	case "create":
		result, err = service.CreatePublicShare(ctx, serverID, declaration)
	case "update":
		result, err = service.UpdatePublicShare(ctx, serverID, channelID, declaration, keepPassword)
	case "revoke":
		result, err = service.RevokePublicShare(ctx, serverID, channelID)
	case "delete":
		result, err = service.DeletePublicShare(ctx, serverID, channelID)
	}
	if err != nil {
		talk.With("public-shares:"+serverID).Warnf("channel %s failed: %v", action, err)
		if errors.Is(err, control.ErrTicketTooLarge) {
			return contract.ErrResponse(req.RequestID, "SHARE-1003", "ERROR", "REQUIRE_ACTION", "public_share.request_too_large", nil)
		}
		return contract.ErrResponse(req.RequestID, "SHARE-1002", "ERROR", "REQUIRE_ACTION", "public_share.rejected", nil)
	}
	return contract.OKResponse(req.RequestID, result)
}

// handlePublicShareListAll implements repo.public_share_list_all: the cached,
// cross-repo aggregate of every owned public share across every activated
// server, so the GUI can render a single panel without opening
// repository.html per repo. Backed by PublicShareSource (cmd/filees keeps it
// warm as each server's projection refreshes); this handler only reads it.
func (s *Server) handlePublicShareListAll(req contract.Request) contract.Response {
	source := s.publicShareSource()
	if source == nil {
		return contract.ErrResponse(req.RequestID, "SHARE-0002", "ERROR", "RETRY", "public_share.list_all_unavailable", nil)
	}
	if snapshot, ok := source.(interface {
		Snapshot() contract.PublicShareListResult
	}); ok {
		return contract.OKResponse(req.RequestID, snapshot.Snapshot())
	}
	return contract.OKResponse(req.RequestID, contract.PublicShareListResult{Shares: source.List(), Stale: true})
}

func (s *Server) handleUploadChannel(req contract.Request, action string) contract.Response {
	service := s.uploadChannelService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "UPLOAD-0001", "ERROR", "RETRY", "upload_channel.unavailable", nil)
	}
	var serverID, repoID, channelID string
	var declaration contract.UploadChannelDeclaration
	switch action {
	case "list":
		var payload contract.UploadChannelListPayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, repoID = payload.ServerID, payload.RepoID
	case "create":
		var payload contract.UploadChannelCreatePayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, repoID, declaration = payload.ServerID, payload.AuthorityRepoID, payload.UploadChannelDeclaration
	case "update":
		var payload contract.UploadChannelUpdatePayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, repoID, channelID, declaration = payload.ServerID, payload.AuthorityRepoID, payload.ChannelID, payload.UploadChannelDeclaration
	case "revoke", "delete":
		var payload contract.UploadChannelChannelPayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, repoID, channelID = payload.ServerID, payload.RepoID, payload.ChannelID
	default:
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	if strings.TrimSpace(serverID) == "" || strings.TrimSpace(repoID) == "" || (req.RepoID != "" && req.RepoID != repoID) || ((action == "update" || action == "revoke" || action == "delete") && strings.TrimSpace(channelID) == "") {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	if (action == "create" || action == "update") && declaration.AuthorityRepoID != repoID {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	repo := s.repoByID(repoID)
	if repo == nil || repo.ServerID() != serverID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	s.mu.RLock()
	activation, ok := s.activations[serverID]
	s.mu.RUnlock()
	if !ok || activation.ClientRole == contract.ClientRoleReadOnly || !activation.CanCreateRepositories || activation.RealmID == "" || repo.Summary().OwnerRealmID != activation.RealmID {
		return contract.ErrResponse(req.RequestID, "UPLOAD-2001", "ERROR", "NONE", "upload_channel.forbidden", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if action == "list" {
		list, err := service.ListUploadChannels(ctx, serverID, repoID)
		if err != nil {
			talk.With("upload-channels:"+serverID).Warnf("channel listing failed: %v", err)
			return contract.ErrResponse(req.RequestID, "UPLOAD-1001", "ERROR", "RETRY", "upload_channel.list_failed", nil)
		}
		return contract.OKResponse(req.RequestID, list)
	}
	var (
		result contract.UploadChannelResult
		err    error
	)
	switch action {
	case "create":
		result, err = service.CreateUploadChannel(ctx, serverID, declaration)
	case "update":
		result, err = service.UpdateUploadChannel(ctx, serverID, channelID, declaration)
	case "revoke":
		result, err = service.RevokeUploadChannel(ctx, serverID, channelID)
	case "delete":
		result, err = service.DeleteUploadChannel(ctx, serverID, channelID)
	}
	if err != nil {
		talk.With("upload-channels:"+serverID).Warnf("channel %s failed: %v", action, err)
		return contract.ErrResponse(req.RequestID, "UPLOAD-1002", "ERROR", "REQUIRE_ACTION", "upload_channel.rejected", nil)
	}
	return contract.OKResponse(req.RequestID, result)
}

// handleShelfList answers what is waiting on one shelf. The channel travels in
// the payload because an owner may hold several; the daemon does not pick one.
func (s *Server) handleShelfList(req contract.Request) contract.Response {
	service := s.uploadChannelService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "UPLOAD-0001", "ERROR", "RETRY", "upload_channel.unavailable", nil)
	}
	var payload contract.ShelfListPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	if strings.TrimSpace(payload.ServerID) == "" || strings.TrimSpace(payload.ChannelID) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	activation, ok := s.activations[payload.ServerID]
	s.mu.RUnlock()
	if !ok || activation.ClientRole == contract.ClientRoleReadOnly || !activation.CanCreateRepositories || activation.RealmID == "" {
		return contract.ErrResponse(req.RequestID, "UPLOAD-2001", "ERROR", "NONE", "upload_channel.forbidden", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	result, err := service.ListShelf(ctx, payload.ServerID, payload.ChannelID)
	if err != nil {
		return contract.ErrResponse(req.RequestID, "UPLOAD-1001", "ERROR", "RETRY", "upload_channel.list_failed", nil)
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleQuarantine(req contract.Request, action string) contract.Response {
	service := s.uploadChannelService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "UPLOAD-0001", "ERROR", "RETRY", "upload_channel.unavailable", nil)
	}
	var serverID, uploadID string
	switch action {
	case "list":
		var payload contract.QuarantineListPayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID = payload.ServerID
	case "hide", "fetch":
		var payload contract.QuarantineItemPayload
		if err := contract.DecodePayload(req.Payload, &payload); err != nil {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		serverID, uploadID = payload.ServerID, payload.UploadID
		if strings.TrimSpace(uploadID) == "" {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
	default:
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	if strings.TrimSpace(serverID) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	activation, ok := s.activations[serverID]
	s.mu.RUnlock()
	if !ok || activation.ClientRole == contract.ClientRoleReadOnly || !activation.CanCreateRepositories || activation.RealmID == "" {
		return contract.ErrResponse(req.RequestID, "UPLOAD-2001", "ERROR", "NONE", "upload_channel.forbidden", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	switch action {
	case "list":
		result, err := service.ListQuarantine(ctx, serverID)
		if err != nil {
			return contract.ErrResponse(req.RequestID, "UPLOAD-1001", "ERROR", "RETRY", "upload_channel.list_failed", nil)
		}
		return contract.OKResponse(req.RequestID, result)
	case "hide":
		result, err := service.HideQuarantine(ctx, serverID, uploadID)
		if err != nil {
			return contract.ErrResponse(req.RequestID, "UPLOAD-1002", "ERROR", "REQUIRE_ACTION", "upload_channel.rejected", nil)
		}
		return contract.OKResponse(req.RequestID, result)
	case "fetch":
		result, err := service.FetchQuarantine(ctx, serverID, uploadID)
		if err != nil {
			return contract.ErrResponse(req.RequestID, "UPLOAD-1002", "ERROR", "REQUIRE_ACTION", "upload_channel.rejected", nil)
		}
		return contract.OKResponse(req.RequestID, result)
	}
	return protoErr(req.RequestID, "proto.invalid_payload", nil)
}

func (s *Server) handleRepoReservationRelease(req contract.Request) contract.Response {
	var payload contract.RepoReservationReleasePayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" || strings.TrimSpace(payload.RepoID) == "" || strings.TrimSpace(payload.Path) == "" || strings.TrimSpace(payload.ExpectedToken) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	if !validReservationPath(payload.Path) {
		return contract.ErrResponse(req.RequestID, "LOCK-2102", "ERROR", "NONE", "reservation.invalid_path", nil)
	}
	repo := s.repoByID(payload.RepoID)
	if repo == nil || repo.ServerID() != payload.ServerID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := repo.ReleaseReservation(ctx, payload.Path, payload.ExpectedToken, payload.ConfirmRisk); err != nil {
		return contract.ErrResponse(req.RequestID, "LOCK-2103", "ERROR", "REQUIRE_ACTION", "reservation.release_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, contract.LockResult{Output: "released"})
}

func (s *Server) handleLockReleaseRequest(req contract.Request) contract.Response {
	service := s.lockReleaseService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "LOCK-2201", "ERROR", "RETRY", "lock_release.unavailable", nil)
	}
	var payload contract.LockReleaseRequestPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" || strings.TrimSpace(payload.RepoID) == "" || !validReservationPath(payload.Path) || strings.TrimSpace(payload.ObservedLockID) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	repo := s.repoByID(payload.RepoID)
	if repo == nil || repo.ServerID() != payload.ServerID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	snap, err := repo.ListReservations(ctx)
	if err != nil || snap.Unknown {
		return contract.ErrResponse(req.RequestID, "LOCK-2202", "ERROR", "RETRY", "lock_release.inspection_failed", nil)
	}
	observed := false
	for _, row := range snap.Reservations {
		if row.Path == payload.Path && row.Token == payload.ObservedLockID && !row.CanRelease {
			observed = true
			break
		}
	}
	if !observed {
		return contract.ErrResponse(req.RequestID, "LOCK-2203", "ERROR", "REQUIRE_ACTION", "lock_release.stale", nil)
	}
	result, err := service.Request(ctx, payload)
	if err != nil {
		return contract.ErrResponse(req.RequestID, "LOCK-2204", "ERROR", "RETRY", "lock_release.request_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleLockReleaseDecision(req contract.Request, accept bool) contract.Response {
	service := s.lockReleaseService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "LOCK-2201", "ERROR", "RETRY", "lock_release.unavailable", nil)
	}
	var payload contract.LockReleaseDecisionPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.ServerID) == "" || strings.TrimSpace(payload.RequestID) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	projected, ok := s.projectedLockRelease(payload.ServerID, payload.RequestID)
	if !ok || projected.Role != "holder" || projected.State != "pending" {
		return contract.ErrResponse(req.RequestID, "LOCK-2205", "ERROR", "REQUIRE_ACTION", "lock_release.not_pending", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var result contract.LockReleaseRequest
	var err error
	if !accept {
		result, err = service.Dismiss(ctx, payload)
	} else {
		repo := s.repoByID(projected.RepoID)
		if repo == nil || repo.ServerID() != payload.ServerID {
			return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
		}
		snap, listErr := repo.ListReservations(ctx)
		if listErr != nil || snap.Unknown || !containsReleasableReservation(snap.Reservations, projected.Path, projected.ObservedLockID) {
			return contract.ErrResponse(req.RequestID, "LOCK-2203", "ERROR", "REQUIRE_ACTION", "lock_release.stale", nil)
		}
		result, err = service.Accept(ctx, payload)
		if err == nil && result.State == "accepted" {
			err = repo.ReleaseReservation(ctx, projected.Path, projected.ObservedLockID, true)
		}
	}
	if err != nil {
		return contract.ErrResponse(req.RequestID, "LOCK-2206", "ERROR", "REQUIRE_ACTION", "lock_release.decision_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) projectedLockRelease(serverID, requestID string) (contract.LockReleaseRequest, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, request := range s.lockReleaseRequests[serverID] {
		if request.RequestID == requestID {
			return request, true
		}
	}
	return contract.LockReleaseRequest{}, false
}

func containsReleasableReservation(rows []contract.Reservation, path, token string) bool {
	for _, row := range rows {
		if row.Path == path && row.Token == token && row.CanRelease {
			return true
		}
	}
	return false
}

func validReservationPath(value string) bool {
	// Reservation paths belong to the wire protocol and to the repository,
	// not to the host filesystem. They are canonical relative POSIX paths on
	// Windows and OpenBSD alike. filepath.Clean used here before this change;
	// it turned forward slashes into backslashes on Windows and rejected every nested
	// path while accepting some host-shaped paths the protocol does not speak.
	if value == "" || value != strings.TrimSpace(value) || path.IsAbs(value) || path.Clean(value) != value || strings.ContainsAny(value, "\\\x00\r\n") {
		return false
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func (s *Server) handleSystemLifecycle(req contract.Request, restart bool) contract.Response {
	if s.systemLifecycleService() == nil {
		return contract.ErrResponse(req.RequestID, "SYSTEM-0001", "ERROR", "NONE", "system.lifecycle_unavailable", nil)
	}
	action := "shutdown"
	if restart {
		action = "restart"
	}
	return contract.OKResponse(req.RequestID, contract.SystemLifecycleResult{Action: action})
}

func (s *Server) handleRepoDetach(req contract.Request, deleteRepository bool) contract.Response {
	service := s.repositoryLifecycleService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REPO-0001", "ERROR", "RETRY", "repo.lifecycle_unavailable", nil)
	}
	var payload contract.RepoDetachPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	rs := s.repoByID(payload.RepoID)
	if rs == nil || rs.ServerID() != payload.ServerID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	summary := rs.Summary()
	orphan := summary.ServerDeleted && summary.LocalCopyPreserved
	if orphan && (deleteRepository || summary.LocalCleanupPending) {
		if deleteRepository {
			return contract.ErrResponseFrom(req.RequestID, errcat.New("repo.delete_forbidden", nil, nil))
		}
		return contract.ErrResponse(req.RequestID, "REPO-2012", "ERROR", "REQUIRE_ACTION", "repo.detach_failed", nil)
	}
	if !deleteRepository && !summary.Attached && !orphan {
		return contract.ErrResponse(req.RequestID, "REPO-2006", "ERROR", "NONE", "repo.not_attached", nil)
	}
	if summary.AttachmentPolicy == "required" && !deleteRepository {
		return contract.ErrResponse(req.RequestID, "REPO-2010", "ERROR", "NONE", "repo.detach_required_forbidden", nil)
	}
	if payload.DeleteLocal {
		if deleteRepository || orphan || !summary.Attached {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		// Deleting the folder would take unpublished work with it. The user
		// answers that question in the GUI; the daemon never assumes it.
		status := rs.Snapshot()
		pending := status.Pending
		if !payload.DiscardUnpublished && (pending.Added+pending.Modified+pending.Deleted+pending.Renamed+pending.RenameUncertain > 0 || pending.TotalBytes > 0 || status.CommitRecoveryRequired) {
			return contract.ErrResponse(req.RequestID, "REPO-2013", "WARN", "REQUIRE_ACTION", "repo.detach_unpublished_changes", nil)
		}
	}
	if deleteRepository {
		if err := s.ValidateRepositoryDeletion(payload.ServerID, payload.RepoID); err != nil {
			return repositoryDeleteError(req.RequestID, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	var result contract.RepoLifecycleResult
	var err error
	if deleteRepository {
		result, err = service.BeginDelete(ctx, payload.ServerID, payload.RepoID, summary.DisplayName)
	} else {
		result, err = service.BeginDetach(ctx, payload.ServerID, payload.RepoID, false, payload.DeleteLocal)
	}
	if err != nil {
		if deleteRepository && result.ServerDeleteCompleted {
			// DELETE_REPOSITORY crossed its authoritative durable boundary.
			// Recovery issuance and local metadata cleanup are projected as
			// independent pending effects; neither turns the destructive server
			// action into a false failure for the caller.
			return contract.OKResponse(req.RequestID, result)
		}
		if deleteRepository {
			return repositoryDeleteError(req.RequestID, err)
		}
		return contract.ErrResponse(req.RequestID, "REPO-2012", "ERROR", "REQUIRE_ACTION", "repo.detach_failed", map[string]string{"detail": err.Error()})
	}
	if orphan {
		s.dismissDeletedProjection(payload.ServerID, payload.RepoID, true)
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleRepoActivity(req contract.Request) contract.Response {
	source := s.activitySource()
	if source == nil {
		return contract.ErrResponse(req.RequestID, "REPO-3001", "ERROR", "NONE", "repo.activity_unavailable", nil)
	}
	var payload contract.RepoActivityPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	limit := payload.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	entries := activity.LimitGroups(source.List(), limit)
	result := make([]contract.ActivityRecord, len(entries))
	for i, entry := range entries {
		result[i] = contract.ActivityRecord{RepoID: entry.RepoID, Path: entry.Path, Kind: string(entry.Kind), Stage: entry.PresentationStage(), DetectedAt: entry.DetectedAt.Format(time.RFC3339Nano), UpdatedAt: entry.UpdatedAt.Format(time.RFC3339Nano), Revision: entry.Revision, ErrorID: entry.ErrorID, Size: entry.Size}
	}
	var sessions []contract.SessionRecord
	if source, ok := source.(interface {
		Sessions() []activity.SessionEvent
	}); ok {
		for _, event := range source.Sessions() {
			sessions = append(sessions, contract.SessionRecord{ID: event.ID, Phase: event.Phase, Version: event.Version, At: event.At.Format(time.RFC3339Nano)})
		}
	}
	return contract.OKResponse(req.RequestID, contract.RepoActivityResult{Entries: result, Sessions: sessions})
}

// ConversionAuthorityReady distinguishes startup's absent projection from a
// known refusal. It grants no access; ValidateRelocationAdmission still runs.
func (s *Server) ConversionAuthorityReady(serverID, repoID string) bool {
	repo := s.RepoState(serverID, repoID)
	if repo == nil {
		return false
	}
	s.mu.RLock()
	_, activated := s.activations[serverID]
	s.mu.RUnlock()
	state := repo.ProjectedState()
	return activated && state != "" && state != contract.StateInitializing
}

// ValidateRelocationAdmission rechecks current projection/activation after a
// queued wait. Local source/target proof remains the provisioner's job. A
// quiesced/post-rename copy may no longer have an attached runtime.
func (s *Server) ValidateRelocationAdmission(serverID, repoID, repoURL string) error {
	repo, summary, _, ok := s.headRepo("", serverID, repoID)
	if !ok || repo.ProjectedState() != contract.StateActive || summary.URL != repoURL {
		return errors.New("repository relocation authority is no longer available")
	}
	return nil
}

func (s *Server) handleRepoRelocate(req contract.Request) contract.Response {
	service := s.repositoryLifecycleService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REPO-0001", "ERROR", "RETRY", "repo.lifecycle_unavailable", nil)
	}
	var payload contract.RepoRelocatePayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	rs := s.repoByID(payload.RepoID)
	if rs == nil || rs.ServerID() != payload.ServerID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	if !rs.Snapshot().Attached {
		return contract.ErrResponse(req.RequestID, "REPO-2006", "ERROR", "NONE", "repo.not_attached", nil)
	}
	var result contract.RepoLifecycleResult
	var err error
	if payload.PreserveRecovery {
		recovery, ok := service.(interface {
			BeginRecoveryRelocate(string, string, string) (contract.RepoLifecycleResult, error)
		})
		if !ok || !payload.MoveExisting {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		result, err = recovery.BeginRecoveryRelocate(payload.ServerID, payload.RepoID, payload.NewLocalPath)
	} else {
		result, err = service.BeginRelocate(payload.ServerID, payload.RepoID, payload.NewLocalPath, payload.MoveExisting)
	}
	if err != nil {
		return contract.ErrResponse(req.RequestID, "REPO-2007", "ERROR", "REQUIRE_ACTION", "repo.relocation_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

// handleRepoRenameUnportable clears one portable-name refusal by renaming the
// object. Each failure gets its own code, because the interface has to tell a
// name that is still impossible - the person's to fix now - from a file the
// system will not release, which is a wait rather than a mistake.
func (s *Server) handleRepoRenameUnportable(req contract.Request) contract.Response {
	var payload contract.RepoRenameUnportablePayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	rs := s.repoByID(payload.RepoID)
	if rs == nil || rs.ServerID() != payload.ServerID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	if !rs.Snapshot().Attached {
		return contract.ErrResponse(req.RequestID, "REPO-2006", "ERROR", "NONE", "repo.not_attached", nil)
	}
	switch err := rs.RenameUnportable(payload.Path, payload.NewName); {
	case err == nil:
		return contract.OKResponse(req.RequestID, nil)
	case errors.Is(err, ErrRenameNameUnportable):
		return contract.ErrResponse(req.RequestID, "REPO-2019", "ERROR", "REQUIRE_ACTION", "repo.rename_name_unportable", nil)
	case errors.Is(err, ErrRenameTargetExists):
		return contract.ErrResponse(req.RequestID, "REPO-2020", "ERROR", "REQUIRE_ACTION", "repo.rename_target_exists", nil)
	case errors.Is(err, ErrRenameBlockedInUse):
		return contract.ErrResponse(req.RequestID, "REPO-2021", "ERROR", "RETRY", "repo.rename_blocked_in_use", nil)
	default:
		return contract.ErrResponse(req.RequestID, "REPO-2019", "ERROR", "REQUIRE_ACTION", "repo.rename_name_unportable", map[string]string{"detail": err.Error()})
	}
}

func (s *Server) handleRepoLocate(req contract.Request) contract.Response {
	service := s.repositoryLifecycleService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REPO-0001", "ERROR", "RETRY", "repo.lifecycle_unavailable", nil)
	}
	var payload contract.RepoLocatePayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	rs := s.repoByID(payload.RepoID)
	if rs == nil || rs.ServerID() != payload.ServerID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	if !rs.Snapshot().Attached {
		return contract.ErrResponse(req.RequestID, "REPO-2006", "ERROR", "NONE", "repo.not_attached", nil)
	}
	result, err := service.BeginLocate(payload.ServerID, payload.RepoID, payload.ExistingLocalPath)
	if err != nil {
		key := "repo.locate_failed"
		var fault errcat.Fault
		if errors.As(err, &fault) && fault.Code == "REPO-2010" {
			key = string(fault.Key)
		}
		return contract.ErrResponse(req.RequestID, "REPO-2010", "ERROR", "REQUIRE_ACTION", key, map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

// handleRepoLoadDump triggers LOAD_REPOSITORY_DUMP for an already-attached
// repository (create + carrier commit already done through the normal repo
// flow). The server worker is the real authorization boundary
// (session.RealmID derived from the authenticated connection, never this
// payload) - the checks here are the same ergonomics gate every other
// repo-administration command already applies, not the enforcement itself.
func (s *Server) handleRepoLoadDump(req contract.Request) contract.Response {
	service := s.repositoryLifecycleService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REPO-0001", "ERROR", "RETRY", "repo.lifecycle_unavailable", nil)
	}
	var payload contract.RepoLoadDumpPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	rs := s.repoByID(payload.RepoID)
	if rs == nil || rs.ServerID() != payload.ServerID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	if !rs.Snapshot().Attached {
		return contract.ErrResponse(req.RequestID, "REPO-2006", "ERROR", "NONE", "repo.not_attached", nil)
	}
	s.mu.RLock()
	activation, ok := s.activations[payload.ServerID]
	s.mu.RUnlock()
	if !ok || activation.ClientRole == contract.ClientRoleReadOnly || !activation.CanCreateRepositories {
		return contract.ErrResponse(req.RequestID, "REPO-2013", "ERROR", "NONE", "repo.load_dump_forbidden", nil)
	}
	result, err := service.BeginLoadDump(payload.ServerID, payload.RepoID, payload.ApplyCurrentIgnorePolicy, payload.KeepLastRevisions)
	if err != nil {
		return contract.ErrResponse(req.RequestID, "REPO-2014", "ERROR", "REQUIRE_ACTION", "repo.load_dump_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleRepoLifecycleStatus(req contract.Request) contract.Response {
	service := s.repositoryLifecycleService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REPO-0001", "ERROR", "RETRY", "repo.lifecycle_unavailable", nil)
	}
	var payload contract.RepoLifecycleStatusPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	result, err := service.Status(payload.OperationID)
	if err != nil {
		return contract.ErrResponse(req.RequestID, "REPO-2008", "ERROR", "NONE", "repo.lifecycle_operation_not_found", nil)
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleRepoLifecycleRepair(req contract.Request) contract.Response {
	service := s.repositoryLifecycleService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REPO-0001", "ERROR", "RETRY", "repo.lifecycle_unavailable", nil)
	}
	var payload contract.RepoLifecycleRepairPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	payload.OperationID = strings.TrimSpace(payload.OperationID)
	payload.ServerID = strings.TrimSpace(payload.ServerID)
	payload.RepoID = strings.TrimSpace(payload.RepoID)
	payload.Strategy = strings.TrimSpace(payload.Strategy)
	rs := s.repoByID(payload.RepoID)
	if rs == nil || rs.ServerID() != payload.ServerID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	summary := rs.Summary()
	if payload.OperationID == "" || payload.OperationID != summary.LifecycleOperationID {
		return contract.ErrResponse(req.RequestID, "REPO-2008", "ERROR", "NONE", "repo.lifecycle_operation_not_found", nil)
	}
	if (payload.Strategy == "retry" && !summary.CanRetryLifecycle) ||
		(payload.Strategy == "abandon" && !summary.CanAbandonLifecycle) ||
		(payload.Strategy != "retry" && payload.Strategy != "abandon") {
		return contract.ErrResponse(req.RequestID, "REPO-2015", "ERROR", "NONE", "repo.lifecycle_repair_forbidden", nil)
	}
	// Publish an in-progress fence before the worker can run. A successful
	// retry keeps this operation ID visible until the durable workflow reaches
	// its next terminal projection; a synchronous failure restores the prior
	// repair offer.
	generation, claimed := rs.beginLifecycleRepair(summary)
	if !claimed {
		return contract.ErrResponse(req.RequestID, "REPO-2015", "ERROR", "NONE", "repo.lifecycle_repair_forbidden", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result, err := service.Repair(ctx, payload.OperationID, payload.ServerID, payload.RepoID, payload.Strategy)
	if err != nil {
		rs.finishLifecycleRepair(generation, &summary)
		return contract.ErrResponse(req.RequestID, "REPO-2016", "ERROR", "REQUIRE_ACTION", "repo.lifecycle_repair_failed", map[string]string{"detail": err.Error()})
	}
	if payload.Strategy == "abandon" {
		rs.finishLifecycleRepair(generation, nil)
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleRepoAttachApprove(req contract.Request) contract.Response {
	service := s.repositoryLifecycleService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REPO-0001", "ERROR", "RETRY", "repo.lifecycle_unavailable", nil)
	}
	var payload contract.RepoAttachApprovePayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	rs := s.repoByID(payload.RepoID)
	if rs == nil || rs.ServerID() != payload.ServerID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	summary := rs.Summary()
	if summary.Attached {
		return contract.ErrResponse(req.RequestID, "REPO-2003", "ERROR", "NONE", "repo.already_attached", nil)
	}
	// The ordinary attach path starts a full checkout. A shelf must remain
	// unmounted until a depth-empty, read-only recipient path is available.
	if summary.Purpose == contract.RepoPurposeUploadShelf {
		return contract.ErrResponse(req.RequestID, "REPO-2004", "ERROR", "NONE", "repo.not_attachable", nil)
	}
	if rs.ProjectedState() != contract.StateActive || (summary.Access != "r" && summary.Access != "rw") {
		return contract.ErrResponse(req.RequestID, "REPO-2004", "ERROR", "RETRY", "repo.not_attachable", nil)
	}
	result, err := service.ApproveAttach(payload.OperationID, payload.ServerID, payload.RepoID, summary.URL, summary.Access)
	if err != nil {
		return contract.ErrResponse(req.RequestID, "REPO-2005", "ERROR", "REQUIRE_ACTION", "repo.attachment_approval_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleMobilePairingBegin(req contract.Request) contract.Response {
	service := s.mobilePairingService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "MOBILE-0001", "ERROR", "RETRY", "mobile_pairing.unavailable", nil)
	}
	var payload contract.MobilePairingBeginPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	_, ok := s.activations[payload.ServerID]
	s.mu.RUnlock()
	if !ok {
		return contract.ErrResponse(req.RequestID, "MOBILE-1001", "ERROR", "NONE", "mobile_pairing.server_not_activated", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := service.Begin(ctx, payload.ServerID)
	if err != nil {
		return contract.ErrResponse(req.RequestID, "MOBILE-1002", "ERROR", "RETRY", "mobile_pairing.begin_failed", nil)
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleRepoCreateRequest(req contract.Request) contract.Response {
	service := s.repositoryLifecycleService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REPO-0001", "ERROR", "RETRY", "repo.lifecycle_unavailable", nil)
	}
	var payload contract.RepoCreateRequestPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	activation, ok := s.activations[payload.ServerID]
	s.mu.RUnlock()
	if !ok || activation.ClientRole == contract.ClientRoleReadOnly || !activation.CanCreateRepositories {
		return contract.ErrResponse(req.RequestID, "REPO-2001", "ERROR", "NONE", "repo.create_forbidden", nil)
	}
	var result contract.RepoLifecycleResult
	var err error
	if payload.ArchivePath != "" {
		creator, ok := service.(ArchiveCreator)
		if !ok {
			return protoErr(req.RequestID, "proto.invalid_payload", nil)
		}
		result, err = creator.BeginCreateArchive(payload.ServerID, payload.DisplayName, payload.LocalPath, payload.ArchivePath)
	} else {
		result, err = service.BeginCreate(payload.ServerID, payload.DisplayName, payload.LocalPath)
	}
	if err != nil {
		return contract.ErrResponse(req.RequestID, "REPO-2002", "ERROR", "REQUIRE_ACTION", "repo.invalid_local_intent", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleRepoAttachIntent(req contract.Request) contract.Response {
	service := s.repositoryLifecycleService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "REPO-0001", "ERROR", "RETRY", "repo.lifecycle_unavailable", nil)
	}
	var payload contract.RepoAttachIntentPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	rs := s.repoByID(payload.RepoID)
	if rs == nil || rs.ServerID() != payload.ServerID {
		return contract.ErrResponse(req.RequestID, "PROTO-0005", "ERROR", "NONE", "proto.repo_not_found", nil)
	}
	snapshot := rs.Snapshot()
	if snapshot.Attached {
		return contract.ErrResponse(req.RequestID, "REPO-2003", "ERROR", "NONE", "repo.already_attached", nil)
	}
	if snapshot.Purpose == contract.RepoPurposeUploadShelf {
		return contract.ErrResponse(req.RequestID, "REPO-2004", "ERROR", "NONE", "repo.not_attachable", nil)
	}
	result, err := service.BeginAttach(payload.ServerID, payload.RepoID, payload.LocalPath, snapshot.AttachmentPolicy == "required")
	if err != nil {
		return contract.ErrResponse(req.RequestID, "REPO-2002", "ERROR", "REQUIRE_ACTION", "repo.invalid_local_intent", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleActivationBegin(req contract.Request) contract.Response {
	service := s.activationService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "ACTIVATION-0001", "ERROR", "RETRY", "activation.unavailable", nil)
	}
	var payload contract.ActivationBeginPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// Logged on entry, not only on failure. A step that reaches a remote server
	// can legitimately take minutes, and with nothing written until it ends the
	// daemon is indistinguishable from a daemon doing nothing at all - which is
	// exactly how it looked while a user waited after pasting an OTP.
	s.lg.Infof("activation begin: server=%s address=%s", payload.ServerID, payload.ServerAddress)
	result, err := service.Begin(ctx, payload)
	if err != nil {
		s.lg.Warnf("activation begin (server=%s address=%s): %v", payload.ServerID, payload.ServerAddress, err)
		// The reason reaches the person who can act on it. Activation is the
		// first thing a new user does and the last place to hand them a
		// sentence with no cause: without this the daemon knows the address was
		// unreachable, or the invitation was spent, and the interface says only
		// that it could not start. Same defect as RECOVERY-1001 before r696.
		return contract.ErrResponse(req.RequestID, "ACTIVATION-1001", "ERROR", "RETRY", "activation.begin_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleActivationFinish(req contract.Request) contract.Response {
	defer clear(req.Payload)
	service := s.activationService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "ACTIVATION-0001", "ERROR", "RETRY", "activation.unavailable", nil)
	}
	var payload contract.ActivationFinishPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	defer clear(payload.OTP)
	// Activation finish is not one request: it exchanges the OTP, brings up the
	// reverse tunnel, deploys the worker and checks out the service working copy
	// over SVN. Forty-five seconds was a wish rather than a measurement, and on a
	// cold server or a slow link it expired mid-deploy - the same defect
	// RecoveryDownload carried until r695, where a ten-second budget was given to
	// an 859 MB transfer.
	ctx, cancel := context.WithTimeout(context.Background(), activationDeadline)
	defer cancel()
	s.lg.Infof("activation finish: server=%s address=%s", payload.ServerID, payload.ServerAddress)
	started := time.Now()
	result, err := service.Finish(ctx, payload)
	if err != nil {
		s.lg.Warnf("activation finish failed after %s (server=%s address=%s): %v", time.Since(started).Round(time.Second), payload.ServerID, payload.ServerAddress, err)
		return contract.ErrResponse(req.RequestID, "ACTIVATION-1002", "ERROR", "RETRY", "activation.finish_failed", map[string]string{"detail": err.Error()})
	}
	// Logged on success too. Silence used to mean either "still running" or
	// "finished, nothing to report", and telling those apart cost a quarter of
	// an hour of measurement on 2026-09-03 - process lists, netstat, the
	// server's own records - to establish something one line would have said.
	// The state matters as much as the timing: active_profile_pending is a
	// success that leaves the daemon without a usable profile, and it used to
	// reach nobody at all.
	s.lg.Infof("activation finish ok after %s: server=%s state=%s", time.Since(started).Round(time.Second), payload.ServerID, result.State)
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleActivationPending(req contract.Request) contract.Response {
	service := s.activationService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "ACTIVATION-0001", "ERROR", "RETRY", "activation.unavailable", nil)
	}
	var payload contract.ActivationPendingPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := service.Pending(ctx, payload)
	if err != nil {
		s.lg.Warnf("activation pending: %v", err)
		return contract.ErrResponse(req.RequestID, "ACTIVATION-1003", "ERROR", "RETRY", "activation.pending_failed", nil)
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleActivationResume(req contract.Request) contract.Response {
	service := s.activationService()
	if service == nil {
		return contract.ErrResponse(req.RequestID, "ACTIVATION-0001", "ERROR", "RETRY", "activation.unavailable", nil)
	}
	var payload contract.ActivationResumePayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), activationDeadline)
	defer cancel()
	s.lg.Infof("activation resume: server=%s address=%s", payload.ServerID, payload.ServerAddress)
	result, err := service.Resume(ctx, payload)
	if err != nil {
		s.lg.Warnf("activation resume (server=%s address=%s): %v", payload.ServerID, payload.ServerAddress, err)
		return contract.ErrResponse(req.RequestID, "ACTIVATION-1004", "ERROR", "RETRY", "activation.resume_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

// handleHello implements system.hello — capability negotiation (§12).
func (s *Server) handleHello(req contract.Request) contract.Response {
	return contract.OKResponse(req.RequestID, contract.HelloResult{
		DaemonVersion:    s.version(),
		ProtocolVersions: []string{contract.Protocol},
		Capabilities:     s.capabilities(),
	})
}

// handleSystemStatus implements system.status.
func (s *Server) handleSystemStatus(req contract.Request) contract.Response {
	result := contract.SystemStatusResult{
		AnchorReleaseQueue:  s.visibleQueuedReleases(),
		MemorySafety:        s.MemorySafety(),
		SyncPause:           s.pauseStatus(),
		State:               "running",
		UptimeSec:           s.uptime(),
		Repos:               len(s.allRepos()),
		Activations:         s.allActivations(),
		LockReleaseRequests: s.allLockReleaseRequests(),
	}
	if service := s.virtualFoldersService(); service != nil {
		if state, err := service.VirtualFolders(context.Background(), "", nil); err == nil {
			result.VirtualFolders = &state
		}
	}
	if source := s.detachmentSource(); source != nil {
		result.Detachments = source.List()
	}
	if source := s.demoActivationSource(); source != nil {
		result.DemoActivation = source()
	}
	if service := s.realmRemovalService(); service != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if recoveries, err := service.List(ctx); err == nil {
			result.Recoveries = recoveries
		}
	}
	if service := s.updateStatusSource(); service != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if status, err := service.Status(ctx); err == nil {
			result.Update = &status
		}
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleUpdateStatus(req contract.Request) contract.Response {
	service := s.updateStatusSource()
	if service == nil {
		return updateUnavailable(req.RequestID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	result, err := service.Status(ctx)
	if err != nil {
		return contract.ErrResponse(req.RequestID, "UPDATE-1001", "ERROR", "RETRY_BACKOFF", "update.status_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleUpdatePlan(req contract.Request) contract.Response {
	service := s.updateService()
	if service == nil {
		return updateUnavailable(req.RequestID)
	}
	// The bundle is fetched in the background, so a plan is local once it is
	// there; the limit covers reading the channel again on a slow link.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result, err := service.Plan(ctx)
	var downloading interface{ DownloadProgress() (int64, int64) }
	if errors.As(err, &downloading) {
		have, total := downloading.DownloadProgress()
		return contract.ErrResponse(req.RequestID, "UPDATE-1004", "INFO", "RETRY_BACKOFF", "update.downloading", map[string]string{
			"downloaded_bytes": strconv.FormatInt(have, 10), "total_bytes": strconv.FormatInt(total, 10),
		})
	}
	if err != nil {
		return contract.ErrResponse(req.RequestID, "UPDATE-1002", "ERROR", "RETRY_BACKOFF", "update.plan_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func (s *Server) handleUpdateApply(req contract.Request) contract.Response {
	service := s.updateService()
	if service == nil {
		return updateUnavailable(req.RequestID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	result, err := service.Apply(ctx)
	if err != nil {
		return contract.ErrResponse(req.RequestID, "UPDATE-1003", "ERROR", "REQUIRE_ACTION", "update.apply_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, result)
}

func updateUnavailable(requestID string) contract.Response {
	return contract.ErrResponse(requestID, "UPDATE-0001", "ERROR", "NONE", "update.unavailable", nil)
}

// handleRepoList implements repo.list.
func (s *Server) handleRepoList(req contract.Request) contract.Response {
	repos := s.allRepos()
	summaries := make([]contract.RepoSummary, len(repos))
	for i, rs := range repos {
		summaries[i] = rs.Summary()
		if service := s.explorerShortcutService(); service != nil && summaries[i].Attached {
			state, err := service.ExplorerShortcut(context.Background(), summaries[i].ServerID, summaries[i].ID, nil, "")
			if err == nil {
				value := state.Visible
				summaries[i].ExplorerShortcut = &value
			}
		}
	}
	summaries = s.mergeLocalRepositories(summaries)
	for i := range summaries {
		summaries[i].Conversion = s.conversionStatus(summaries[i].ServerID, summaries[i].ID)
	}
	return contract.OKResponse(req.RequestID, contract.RepoListResult{Repos: summaries})
}

// handleRepoStatus implements repo.status — full snapshot (§8).
func (s *Server) handleRepoStatus(req contract.Request) contract.Response {
	if req.RepoID == "" {
		return contract.ErrResponse(req.RequestID,
			"PROTO-0004", "ERROR", "NONE", "proto.missing_repo_id", nil)
	}
	rs := s.repoByID(req.RepoID)
	if rs == nil {
		if local := s.localRepositoryStatus(req.RepoID); local != nil {
			local.Conversion = s.conversionStatus(local.ServerID, local.RepoID)
			return contract.OKResponse(req.RequestID, *local)
		}
		return contract.ErrResponse(req.RequestID,
			"PROTO-0005", "ERROR", "NONE", "proto.repo_not_found",
			map[string]string{"repo_id": req.RepoID})
	}
	snapshot := rs.Snapshot()
	snapshot.Conversion = s.conversionStatus(snapshot.ServerID, snapshot.RepoID)
	return contract.OKResponse(req.RequestID, snapshot)
}

// handleErrorList implements error.list — returns recent structured errors from
// the repo's errors.jsonl log. Accepts optional ErrorListPayload for filtering.
func (s *Server) handleErrorList(req contract.Request) contract.Response {
	var pl contract.ErrorListPayload
	_ = contract.DecodePayload(req.Payload, &pl)

	limit := pl.Limit
	if limit <= 0 {
		limit = 20
	}

	var repos []*RepoState
	if pl.RepoID != "" {
		rs := s.repoByID(pl.RepoID)
		if rs == nil {
			return contract.ErrResponse(req.RequestID,
				"PROTO-0005", "ERROR", "NONE", "proto.repo_not_found",
				map[string]string{"repo_id": pl.RepoID})
		}
		repos = []*RepoState{rs}
	} else {
		repos = s.allRepos()
	}

	var records []contract.ErrorRecord
	for _, rs := range repos {
		logPath := filepath.Join(rs.localPath, ".filees", "logs", "errors.jsonl")
		lines := readLastErrors(logPath, limit)
		for _, l := range lines {
			if r := parseErrLine(l, rs.id); r != nil {
				records = append(records, *r)
			}
		}
	}
	records = sortAndLimitErrors(records, limit)

	return contract.OKResponse(req.RequestID, contract.ErrorListResult{Errors: records})
}

// sortAndLimitErrors defines error.list ordering: oldest first across all
// repositories. Ties are deterministic so map iteration order cannot leak into
// the IPC response. Consumers that present newest-first may safely reverse it.
func sortAndLimitErrors(records []contract.ErrorRecord, limit int) []contract.ErrorRecord {
	sort.SliceStable(records, func(i, j int) bool {
		left, leftErr := time.Parse(time.RFC3339Nano, records[i].TS)
		right, rightErr := time.Parse(time.RFC3339Nano, records[j].TS)
		if leftErr == nil && rightErr == nil && !left.Equal(right) {
			return left.Before(right)
		}
		if records[i].TS != records[j].TS {
			return records[i].TS < records[j].TS
		}
		if records[i].RepoID != records[j].RepoID {
			return records[i].RepoID < records[j].RepoID
		}
		return records[i].ID < records[j].ID
	})
	if len(records) > limit {
		return records[len(records)-limit:]
	}
	return records
}

// handleRepoLockUnlock implements repo.lock and repo.unlock.
func (s *Server) handleRepoLockUnlock(req contract.Request, lock bool) contract.Response {
	if req.RepoID == "" {
		return protoErr(req.RequestID, "proto.missing_repo_id", nil)
	}
	rs := s.repoByID(req.RepoID)
	if rs == nil {
		return protoErr(req.RequestID, "proto.repo_not_found",
			map[string]string{"repo_id": req.RepoID})
	}
	if lock {
		s.mu.RLock()
		activation, activated := s.activations[rs.ServerID()]
		s.mu.RUnlock()
		if activated && activation.RealmAlias == "" {
			return contract.ErrResponse(req.RequestID, "REALM-2001", "ERROR", "REQUIRE_ACTION", "realm.alias_required", nil)
		}
	}
	var pl contract.RepoLockPayload
	if err := contract.DecodePayload(req.Payload, &pl); err != nil || len(pl.Paths) == 0 {
		return protoErr(req.RequestID, "proto.invalid_payload",
			map[string]string{"detail": "paths must be a non-empty array"})
	}

	// Validate that every path is absolute and inside the repo's working copy.
	sep := string(filepath.Separator)
	for _, p := range pl.Paths {
		if !filepath.IsAbs(p) {
			return contract.ErrResponse(req.RequestID,
				"LOCK-2002", "ERROR", "REQUIRE_ACTION", "lock.invalid_path",
				map[string]string{"path": p, "detail": "path must be absolute"})
		}
		clean := filepath.Clean(p)
		wc := filepath.Clean(rs.localPath)
		if clean != wc && !strings.HasPrefix(clean, wc+sep) {
			return contract.ErrResponse(req.RequestID,
				"LOCK-2002", "ERROR", "REQUIRE_ACTION", "lock.invalid_path",
				map[string]string{"path": p, "detail": "path is outside repository working copy"})
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var out string
	var err error
	if lock {
		out, err = rs.Lock(ctx, pl.Paths)
	} else {
		out, err = rs.Unlock(ctx, pl.Paths)
	}
	if err != nil {
		// A foreign hold is not a generic failure: it is somebody working on
		// the file right now, and the user can act on that only if told who
		// and until when. Both are known here, so they are sent as structured
		// details under their own message key rather than flattened into a
		// sentence the presentation layer would have to parse.
		var held *passport.HeldByOther
		var fault errcat.Fault
		if errors.As(err, &fault) {
			return contract.ErrResponseFrom(req.RequestID, fault)
		}
		if errors.As(err, &held) {
			details := map[string]string{"path": filepath.Base(held.Path)}
			if !held.Until.IsZero() {
				details["until"] = held.Until.UTC().Format(time.RFC3339)
			}
			if label := s.resolveHolderLabel(ctx, rs.ServerID(), held.Holder); label != "" {
				details["holder"] = label
			}
			return contract.ErrResponse(req.RequestID,
				"LOCK-2001", "ERROR", "REQUIRE_ACTION", "lock.held_by_other", details)
		}
		if lock && notPublishedYet(err) {
			details := map[string]string{}
			if len(pl.Paths) == 1 {
				details["path"] = filepath.Base(pl.Paths[0])
			}
			return contract.ErrResponse(req.RequestID,
				"LOCK-2003", "WARN", "RETRY_LOCAL", "lock.not_published", details)
		}
		return contract.ErrResponse(req.RequestID,
			"LOCK-2001", "ERROR", "REQUIRE_ACTION", "lock.operation_failed",
			map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, contract.LockResult{Output: out})
}

// notPublishedYet recognises a lock of a file Subversion does not know yet:
// new in the working copy and not published (E155010 "The node ... was not
// found", E200009 "not under version control"). Borrowing needs the file on
// the server, so the answer is "after the first publication", not a failed
// operation with Subversion's raw text (owner's report, 2026-09-24).
func notPublishedYet(err error) bool {
	text := err.Error()
	return strings.Contains(text, "E155010") || strings.Contains(text, "E200009")
}

func (s *Server) handleRepoPublish(req contract.Request) contract.Response {
	if req.RepoID == "" {
		return protoErr(req.RequestID, "proto.missing_repo_id", nil)
	}
	rs := s.repoByID(req.RepoID)
	if rs == nil {
		return protoErr(req.RequestID, "proto.repo_not_found", map[string]string{"repo_id": req.RepoID})
	}
	var payload contract.RepoPublishPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	ctx = runtime.WithDraft(ctx, payload.DraftToken)
	rev, err := rs.Publish(ctx, payload.Comment)
	if err != nil {
		var fault errcat.Fault
		if errors.As(err, &fault) {
			return contract.ErrResponseFrom(req.RequestID, fault)
		}
		if errors.Is(err, runtime.ErrDraftExpired) || errors.Is(err, runtime.ErrSyncPaused) {
			return draftError(req.RequestID, err)
		}
		if errors.Is(err, shout.ErrNothingToPublish) {
			return contract.ErrResponse(req.RequestID, "SHOUT-1001", "ERROR", "REQUIRE_ACTION", "shout.nothing_to_publish", nil)
		}
		if errors.Is(err, shout.ErrEmptyComment) || errors.Is(err, shout.ErrCommentHasControl) || errors.Is(err, shout.ErrCommentTooLong) {
			return contract.ErrResponse(req.RequestID, "SHOUT-1001", "ERROR", "REQUIRE_ACTION", "shout.invalid_comment", nil)
		}
		if strings.Contains(err.Error(), "REPO_READ_ONLY") {
			return contract.ErrResponse(req.RequestID, "SHOUT-1002", "ERROR", "NONE", "shout.read_only", nil)
		}
		return contract.ErrResponse(req.RequestID, "SHOUT-1003", "ERROR", "REQUIRE_ACTION", "shout.publish_failed", map[string]string{"detail": err.Error()})
	}
	return contract.OKResponse(req.RequestID, contract.RepoPublishResult{Revision: rev})
}

func (s *Server) handleNoticeList(req contract.Request) contract.Response {
	const acknowledgedLimit = 50
	s.mu.RLock()
	source := s.serverNotices
	repos := make([]*RepoState, 0, len(s.repos))
	for _, rs := range s.repos {
		repos = append(repos, rs)
	}
	s.mu.RUnlock()
	var notices []contract.Notice
	if source != nil {
		items, err := source.Notices()
		if err != nil {
			return contract.ErrResponse(req.RequestID, "SHOUT-1004", "ERROR", "RETRY_LOCAL", "shout.list_failed", nil)
		}
		notices = append(notices, items...)
	}
	for _, rs := range repos {
		items, err := rs.Notices()
		if err != nil {
			return contract.ErrResponse(req.RequestID, "SHOUT-1004", "ERROR", "RETRY_LOCAL", "shout.list_failed", map[string]string{"detail": err.Error()})
		}
		notices = append(notices, items...)
	}
	if notices == nil {
		notices = []contract.Notice{}
	}
	sort.SliceStable(notices, func(i, j int) bool {
		if notices[i].CreatedAt == notices[j].CreatedAt {
			if notices[i].Revision == notices[j].Revision {
				return notices[i].ID > notices[j].ID
			}
			return notices[i].Revision > notices[j].Revision
		}
		return notices[i].CreatedAt > notices[j].CreatedAt
	})
	recent := notices[:0]
	acknowledged := 0
	for _, notice := range notices {
		if notice.Acked && !(notice.Source == "server" && notice.Status == "active") {
			if acknowledged >= acknowledgedLimit {
				continue
			}
			acknowledged++
		}
		recent = append(recent, notice)
	}
	notices = recent
	return contract.OKResponse(req.RequestID, contract.NoticeListResult{Notices: notices})
}

func (s *Server) handleNoticeAck(req contract.Request) contract.Response {
	var payload contract.NoticeAckPayload
	if err := contract.DecodePayload(req.Payload, &payload); err != nil || strings.TrimSpace(payload.NoticeID) == "" {
		return protoErr(req.RequestID, "proto.invalid_payload", nil)
	}
	s.mu.RLock()
	source := s.serverNotices
	repos := make([]*RepoState, 0, len(s.repos))
	for _, rs := range s.repos {
		repos = append(repos, rs)
	}
	s.mu.RUnlock()
	for _, rs := range repos {
		if err := rs.AckNotice(payload.NoticeID); err != nil {
			return contract.ErrResponse(req.RequestID, "SHOUT-1005", "ERROR", "RETRY_LOCAL", "shout.ack_failed", map[string]string{"detail": err.Error()})
		}
	}
	if source != nil {
		if err := source.Ack(payload.NoticeID); err != nil {
			return contract.ErrResponse(req.RequestID, "SHOUT-1005", "ERROR", "RETRY_LOCAL", "shout.ack_failed", nil)
		}
	}
	return contract.OKResponse(req.RequestID, map[string]bool{"acked": true})
}

// jsonErrLine is the on-disk format written by errmap.Sink.
type jsonErrLine struct {
	TS       string `json:"ts"`
	Scope    string `json:"scope"`
	Code     string `json:"code"`
	Key      string `json:"key"`
	Severity string `json:"severity"`
	Hint     string `json:"hint"`
	Msg      string `json:"msg"`
	Details  string `json:"details"`
}

func parseErrLine(raw, defaultRepoID string) *contract.ErrorRecord {
	var e jsonErrLine
	if json.Unmarshal([]byte(raw), &e) != nil {
		return nil
	}
	return &contract.ErrorRecord{
		ID:         e.TS + ":" + e.Code, // deterministic, good enough for v1
		TS:         e.TS,
		RepoID:     defaultRepoID,
		Code:       e.Code,
		Severity:   e.Severity,
		Hint:       e.Hint,
		MessageKey: e.Key,
		Msg:        e.Msg,
		Details:    e.Details,
	}
}

// resolveHolderLabel turns an opaque instance UID into something a person
// recognises. It fails soft on purpose: an unavailable control worker must
// degrade the message to "somebody else" rather than withhold the far more
// useful fact that the file is held at all.
func (s *Server) resolveHolderLabel(ctx context.Context, serverID, holder string) string {
	if holder == "" || serverID == "" {
		return ""
	}
	resolver := s.ownerLabelResolver()
	if resolver == nil {
		return ""
	}
	labels, err := resolver.Resolve(ctx, serverID, []string{holder})
	if err != nil {
		return ""
	}
	return labels[holder]
}

// activationDeadline bounds one activation step.
//
// It has been 45 seconds and it has been thirty minutes, and both were wrong in
// the same way: a number chosen instead of a measurement. Forty-five seconds
// expired mid-deploy on a cold server. Thirty minutes meant that on 2026-09-03 a
// wedged activation was indistinguishable from a working one for a quarter of an
// hour, while the daemon held everything it knew and said none of it.
//
// Ten minutes, because a deadline is the wrong instrument for "is this making
// progress" and must not be the only one. What makes a shorter bound safe is the
// step logging below: slow is now distinguishable from stuck without waiting for
// the timer, so the deadline only has to be longer than a healthy activation
// rather than longer than any imaginable one.
//
// It also stays well inside the server's operation_ttl, so a client that gives
// up leaves an operation the server still holds - which is what makes resuming
// possible instead of forcing a fresh ticket.
const activationDeadline = 10 * time.Minute

//
// Thirty minutes is only bearable because the step is logged when it starts.
// A long deadline with no sign of life is worse than a short one: the user
// cannot tell work from a hang, and waits out the whole budget before being
// told anything. If the entry log above is ever removed, this number has to
// come down with it.
