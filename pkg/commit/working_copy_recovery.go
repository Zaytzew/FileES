package commit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"filees/pkg/client"
	contract "filees/pkg/contract/v1"
)

const workingCopyRecoveryName = "working-copy-recovery.json"

// An explicit preservation request must finish before SVN can resume. Its
// presence is a fence even for a later nocfapi build or corrupt evidence.
const RecoveryPreservePendingName = "recovery-preserve.pending.json"

var ErrWorkingCopyRecoveryPending = errors.New("unfinished local SVN operation is awaiting recovery")

func IsWorkingCopyRecoveryWaiting(err error) bool {
	var decision *client.ProjectionConflictError
	return errors.As(err, &decision) || errors.Is(err, ErrWorkingCopyRecoveryPending) || errors.Is(err, ErrLocalStatusBusy) || errors.Is(err, client.ErrPullPaused)
}

func (s *Service) EnterPull(ctx context.Context) (context.Context, func(), error) {
	return s.Pause.EnterPull(ctx, s.repoID)
}

func workingCopyRecoveryPath(wc string) string {
	return filepath.Join(wc, ".filees", "state", workingCopyRecoveryName)
}

// This marker is only a conservative writer fence, never deletion authority.
// Unknown/unreadable metadata also holds the fence. SVN owns its work queue.
func HasPendingWorkingCopyRecovery(wc string) bool {
	if hasReceivedDirectoryIntent(wc) {
		return true
	}
	_, err := os.Lstat(workingCopyRecoveryPath(wc))
	return !errors.Is(err, os.ErrNotExist)
}

func (s *Service) setWorkingCopyRecovery(wc, phase string, cause error) error {
	s.workingRecoveryRequired.Store(true)
	status := &contract.WorkingCopyRecoveryStatus{Phase: phase}
	if cause != nil {
		status.Detail = cause.Error()
	}
	var decision *client.ProjectionConflictError
	if errors.As(cause, &decision) {
		status.Phase, status.Detail = "decision_required", ""
		status.Revision, status.RetainedTotal = decision.Revision, len(decision.Files)
		for _, file := range decision.Files[:min(len(decision.Files), 256)] {
			status.Retained = append(status.Retained, contract.WorkingCopyRetainedFile{Path: file.Path, Reason: file.Reason})
		}
	}
	marker := workingCopyRecoveryMarker{"filees.working-copy-recovery/v1", wc, status}
	raw, err := json.Marshal(marker)
	if err == nil {
		err = atomicWriteStringInExistingDir(workingCopyRecoveryPath(wc), string(raw))
	}
	if err != nil {
		status.Phase, status.Detail = "blocked", "persist local recovery: "+err.Error()
	}
	if s.OnWorkingCopyRecovery != nil {
		s.OnWorkingCopyRecovery(status)
	}
	return err
}

type workingCopyRecoveryMarker struct {
	Schema string `json:"schema"`
	Root   string `json:"root"`
	*contract.WorkingCopyRecoveryStatus
}

// This hint only avoids replaying SVN while the SAME projection is blocked.
// It never clears a fence or authorizes filesystem changes. Corrupt/foreign
// markers fall back to the conservative normal recovery path.
func hasRetainedDecision(wc string) bool {
	return readRetainedDecision(wc) != nil
}

func readRetainedDecision(wc string) *contract.WorkingCopyRecoveryStatus {
	f, err := os.Open(workingCopyRecoveryPath(wc))
	if err != nil {
		return nil
	}
	defer f.Close()
	var marker workingCopyRecoveryMarker
	if json.NewDecoder(io.LimitReader(f, 256<<10)).Decode(&marker) != nil {
		return nil
	}
	if marker.Schema != "filees.working-copy-recovery/v1" || marker.Root != wc ||
		marker.WorkingCopyRecoveryStatus == nil || marker.Phase != "decision_required" || marker.RetainedTotal <= 0 || len(marker.Retained) == 0 {
		return nil
	}
	return marker.WorkingCopyRecoveryStatus
}

// DeferWorkingCopyRecovery keeps paused startup work ahead of publication and
// the unchanged-HEAD shortcut. It performs no filesystem or SVN mutation while
// paused. Every paused restart establishes this fence again; the first admitted
// poll persists the normal recovery marker before cleanup/update.
func (s *Service) DeferWorkingCopyRecovery() {
	s.workingRecoveryRequired.Store(true)
	if s.OnWorkingCopyRecovery != nil {
		s.OnWorkingCopyRecovery(&contract.WorkingCopyRecoveryStatus{Phase: "waiting"})
	}
}

// RecoverWorkingCopy is startup-only before the service's periodic workers.
// It does not call another locking service method from a native callback.
func (s *Service) RecoverWorkingCopy(ctx context.Context, wc string) (string, error) {
	s.wcOpMu.Lock()
	defer s.wcOpMu.Unlock()
	return s.recoverWorkingCopy(ctx, wc)
}

// ReceiveWorkingCopy is the automatic read-only pipeline's guarded update.
// A stopped pull leaves the same recovery fence as the read-write pipeline;
// on resume cleanup precedes update, rather than every tick reporting WC busy.
func (s *Service) ReceiveWorkingCopy(ctx context.Context, wc string) (string, error) {
	if s.workingRecoveryRequired.Load() || HasPendingWorkingCopyRecovery(wc) {
		return s.RecoverWorkingCopy(ctx, wc)
	}
	var out string
	err := s.WithWorkingCopyWrite(ctx, wc, func() error {
		var err error
		out, err = s.Cli.Update(ctx, wc)
		if errors.Is(err, client.ErrPullPaused) {
			if persistErr := s.setWorkingCopyRecovery(wc, "waiting", nil); persistErr != nil {
				err = persistErr
			}
		}
		return err
	})
	return out, err
}

func (s *Service) recoverWorkingCopy(ctx context.Context, wc string) (out string, resultErr error) {
	defer func() { s.recoveryRetry.record(resultErr) }()
	if _, err := os.Lstat(filepath.Join(wc, ".filees", "state", RecoveryPreservePendingName)); !errors.Is(err, os.ErrNotExist) {
		if prior := readRetainedDecision(wc); prior != nil && s.OnWorkingCopyRecovery != nil {
			s.OnWorkingCopyRecovery(prior)
		}
		return "", ErrWorkingCopyRecoveryPending
	}
	if HasUnresolvedCommit(wc) || HasPendingLocalTransaction(wc) {
		return "", ErrWorkingCopyRecoveryPending
	}
	if prior := readRetainedDecision(wc); prior != nil && prior.Retained[0].Reason != client.ProjectionOrdinary && prior.Retained[0].Reason != client.ProjectionUnlistedLocal {
		// Recheck under this writer, without another cleanup/update or a flash
		// of fictitious "running" progress. New server files are never discarded.
		if projection, ok := s.Cli.(client.LocalProjectionCompleter); ok {
			if err := projection.CompleteWorkingCopyProjection(ctx, wc); err != nil {
				var decision *client.ProjectionConflictError
				if errors.As(err, &decision) {
					return "", errors.Join(err, s.setWorkingCopyRecovery(wc, "decision_required", err))
				}
				phase := "blocked"
				if ctx.Err() != nil || IsWorkingCopyRecoveryWaiting(err) || client.IsNetworkError(err) {
					phase = "waiting"
				}
				// An unsuccessful observation does not erase the last confirmed inventory
				// or turn it back into a replayable SVN operation after restart.
				prior.Phase, prior.Detail = phase, err.Error()
				s.workingRecoveryRequired.Store(true)
				if s.OnWorkingCopyRecovery != nil {
					s.OnWorkingCopyRecovery(prior)
				}
				return "", err
			}
		}
		// A successful projection check is not completion: SVN and the final
		// projection must still finish before clearing the durable fence below.
	}
	if err := s.setWorkingCopyRecovery(wc, "running", nil); err != nil {
		return "", err
	}
	queueDrained := false
	defer func() {
		if resultErr == nil || queueDrained {
			return
		}
		phase := "blocked"
		if ctx.Err() != nil || IsWorkingCopyRecoveryWaiting(resultErr) || client.IsNetworkError(resultErr) {
			phase = "waiting"
		}
		resultErr = errors.Join(resultErr, s.setWorkingCopyRecovery(wc, phase, resultErr))
	}()
	if _, err := s.Cli.Cleanup(ctx, wc); err != nil {
		return "", err
	}
	if err := s.reconcileReceivedDirectories(ctx, wc); err != nil {
		return "", err
	}
	status, err := s.Cli.Status(ctx, wc, nil)
	if err != nil {
		return "", err
	}
	blocked, err := s.blocksIncomingUpdate(ctx, wc, status)
	if err != nil {
		return "", err
	}
	if blocked {
		// Cleanup has positively drained the SVN work queue. These are the
		// user's local removals waiting to publish, not unfinished SVN work.
		// Retaining our fence here would prevent the very commit we await.
		if err := s.completeWorkingCopyProjection(ctx, wc); err != nil {
			return "", err
		}
		if err := s.finishWorkingCopyRecovery(wc); err != nil {
			return "", err
		}
		queueDrained = true
		return "", ErrWorkingCopyRecoveryPending
	}
	out, err = s.Cli.Update(ctx, wc)
	if err != nil {
		return out, err
	}
	s.ReconcileUpdateConflicts(ctx, wc, out)
	if err := s.completeWorkingCopyProjection(ctx, wc); err != nil {
		return out, err
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if err := s.finishWorkingCopyRecovery(wc); err != nil {
		return out, err
	}
	return out, nil
}

func (s *Service) completeWorkingCopyProjection(ctx context.Context, wc string) error {
	if projection, ok := s.Cli.(client.LocalProjectionCompleter); ok {
		return projection.CompleteWorkingCopyProjection(ctx, wc)
	}
	return nil
}

func (s *Service) finishWorkingCopyRecovery(wc string) error {
	if err := os.Remove(workingCopyRecoveryPath(wc)); err != nil {
		return err
	}
	s.workingRecoveryRequired.Store(false)
	if s.OnWorkingCopyRecovery != nil {
		s.OnWorkingCopyRecovery(nil)
	}
	return nil
}
