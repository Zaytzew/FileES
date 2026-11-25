package commit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	"filees/internal/durable"
	"filees/pkg/client"
	contract "filees/pkg/contract/v1"
	"filees/pkg/portablepath"
	"github.com/google/uuid"
)

const caseRenameIntentName = "case-rename.pending.json"
const caseRenameSchema = "filees.case-rename/v1"

var errCaseRenamePending = errors.New("a confirmed filename decision is awaiting reconciliation")

type caseRenameClient interface {
	client.RemoteTreeMover
	ReceivedCaseShadow(context.Context, string, client.CaseShadowSelection) (string, int64, error)
	SettleReceivedCaseShadow(context.Context, string, client.CaseShadowSelection, int64, func() bool) error
	HistoryRepositoryUUID(context.Context, string) (string, error)
	PlanCaseShadow(context.Context, string, client.CaseShadowSelection) (int64, error)
	FinishCaseShadow(context.Context, string, client.CaseShadowSelection, int64) error
}

type caseRenameDecision struct {
	Schema, RepoID, ClientUUID, WC, RootID, StateID string
	Selection                                       client.CaseShadowSelection
	Origin                                          int64
	received                                        bool      // local-only plan; never journaled or sent to the editor
	expires                                         time.Time // intentionally not journaled: persisted state never authorizes a send
}

func caseRenameStateDir(wc string) string { return filepath.Join(wc, ".filees", "state") }
func caseRenameIntentPath(wc string) string {
	return filepath.Join(caseRenameStateDir(wc), caseRenameIntentName)
}

func HasPendingCaseRename(wc string) bool {
	if wc == "" {
		return false
	}
	_, err := os.Lstat(caseRenameIntentPath(wc))
	return !errors.Is(err, os.ErrNotExist)
}

func (s *Service) CaseRenameAvailable() bool {
	c, ok := s.Cli.(caseRenameClient)
	return goruntime.GOOS == "windows" && !s.Anchor && !s.Rules.NeedsLock && !s.Rules.LockFirst &&
		s.BeginPublish == nil && ok && c.RemoteTreeMovesEnabled()
}

// CaseRename serializes the one user decision with the actual WC writer.
// admit checks the current attachment/grant again immediately before effects.
// Subversion enforces remote authz and locks independently of that projection.
func (s *Service) CaseRename(ctx context.Context, req contract.CaseRenameRequest, admit func() bool) (*contract.CaseRenameResult, error) {
	if !s.CaseRenameAvailable() || admit == nil || !admit() {
		return nil, errors.ErrUnsupported
	}
	leave, err := s.Pause.Enter(ctx, s.repoID, false)
	if err != nil {
		return nil, err
	}
	defer leave()
	release, err := s.Admission.EnterContext(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if !s.wcOpMu.TryLock() {
		return nil, ErrLocalStatusBusy
	}
	defer s.wcOpMu.Unlock()
	wc := s.wc
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(wc) || s.repoID == "" || s.UUID == "" || !admit() ||
		(s.SyncHeld != nil && s.SyncHeld()) || s.workingRecoveryRequired.Load() ||
		HasPendingWorkingCopyRecovery(wc) || HasUnresolvedCommit(wc) ||
		HasPendingFileRelease(wc) || HasPendingRemoteTree(wc) || HasPendingRemoteFileDelete(wc) {
		return nil, ErrLocalStatusBusy
	}
	if err := s.requireIdleCommitWriter(ctx, wc); err != nil {
		return nil, err
	}
	s.mu.Lock()
	staged := len(s.staging) != 0
	s.mu.Unlock()
	if req.Action != "resume" && staged {
		return nil, ErrLocalStatusBusy
	}
	pending := HasPendingCaseRename(wc)
	if pending != (req.Action == "resume") {
		return nil, errCaseRenamePending
	}
	if s.HostGate != nil {
		release, err := s.HostGate.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	if s.RepoMtx != nil {
		release, err := s.RepoMtx.Lock(ctx, s.RepoURL)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	c := s.Cli.(caseRenameClient)
	var decision *caseRenameDecision
	switch req.Action {
	case "plan", "discover":
		s.caseRenamePlan = nil
		discover := req.Action == "discover"
		if req.PlanID != "" || len(req.Path) > 4096 || !safeIntentPath(req.Path) || (discover && req.NewName != "") ||
			(!discover && (len(req.NewName) > 255 || portablepath.SegmentProblem(req.NewName) != nil ||
				!strings.EqualFold(path.Ext(req.Path), path.Ext(req.NewName)))) {
			return nil, errors.New("invalid or incompatible filename")
		}
		peer := conflictCaseAlias(wc, req.Path)
		if peer == "" {
			return nil, errors.New("case conflict no longer has the indicated alias")
		}
		rootID, stateID, err := caseRenameDirectoryIDs(wc)
		if err != nil {
			return nil, err
		}
		head, err := s.Cli.Revision(ctx, s.RepoURL)
		if err != nil {
			return nil, err
		}
		repoUUID, err := c.HistoryRepositoryUUID(ctx, s.RepoURL)
		if err != nil {
			return nil, err
		}
		sel := client.CaseShadowSelection{Move: client.RemoteTreeMove{
			RootURL: s.RepoURL, UUID: repoUUID, BaseRevision: head, OperationID: uuid.NewString(),
			Source: req.Path, Destination: path.Join(path.Dir(req.Path), req.NewName),
			Message: "FileES: preserve both files with distinct names",
		}, Sibling: peer}
		var origin int64
		state := "planned"
		if discover {
			sel.Move.Destination, origin, err = c.ReceivedCaseShadow(ctx, wc, sel)
			if err == nil && sel.Move.Destination == "" && admit() {
				return &contract.CaseRenameResult{State: "needs_name", Source: req.Path}, nil
			}
			state = "received"
		} else {
			origin, err = c.PlanCaseShadow(ctx, wc, sel)
		}
		if err != nil {
			return nil, err
		}
		if !admit() {
			return nil, errors.ErrUnsupported
		}
		decision = &caseRenameDecision{Schema: caseRenameSchema, RepoID: s.repoID, ClientUUID: s.UUID,
			WC: wc, RootID: rootID, StateID: stateID, Selection: sel, Origin: origin, received: discover, expires: time.Now().Add(5 * time.Minute)}
		s.caseRenamePlan = decision
		m := sel.Move
		return &contract.CaseRenameResult{State: state, PlanID: m.OperationID, Source: m.Source,
			Sibling: peer, Destination: m.Destination, BaseRevision: head}, nil
	case "apply", "settle_received":
		decision = s.caseRenamePlan
		if req.Path != "" || req.NewName != "" || decision == nil || decision.received != (req.Action == "settle_received") ||
			req.PlanID != decision.Selection.Move.OperationID ||
			!time.Now().Before(decision.expires) {
			return nil, errors.New("filename decision is no longer current")
		}
		s.caseRenamePlan = nil
	case "resume":
		if req.Path != "" || req.NewName != "" || req.PlanID != "" {
			return nil, errors.New("unexpected arguments when resuming a filename decision")
		}
		var err error
		decision, err = readCaseRenameDecision(wc)
		if err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("unknown filename decision action")
	}
	if err := s.validateCaseRenameDecision(decision); err != nil {
		return nil, err
	}
	result := &contract.CaseRenameResult{State: "pending"}
	err = withCaseRenameDirectories(wc, decision.RootID, decision.StateID, func() error {
		if err := CheckAnchorIntegrity(wc, []string{"."}); err != nil {
			return err
		}
		done := s.setOperation("sync")
		defer done()
		m := decision.Selection.Move
		if req.Action == "settle_received" {
			if !admit() || ctx.Err() != nil {
				return errors.ErrUnsupported
			}
			if err := c.SettleReceivedCaseShadow(ctx, wc, decision.Selection, decision.Origin, admit); err != nil {
				return err
			}
			rows, err := s.Cli.Status(ctx, wc, nil)
			if err != nil {
				return err
			}
			s.publishConflictCount(len(workingCopyConflictPaths(rows)))
			result.State = "completed"
			return nil
		}
		if req.Action == "apply" {
			// Check every predicate again after the user confirms. A saved
			// journal is evidence of a possibly sent operation, not a retry queue.
			proof, err := c.PlanCaseShadow(ctx, wc, decision.Selection)
			if err != nil {
				return err
			}
			if proof != decision.Origin {
				return errors.New("case conflict proof changed")
			}
			rows, err := s.Cli.Status(ctx, wc, nil)
			if err != nil {
				return err
			}
			if BlocksUpdate(wc, rows) {
				return errors.New("a different local removal prevents the update")
			}
			if s.CheckPublication != nil {
				if err := s.CheckPublication(ctx); err != nil {
					return err
				}
			}
			if !admit() || ctx.Err() != nil {
				return errors.ErrUnsupported
			}
			if HasPendingCaseRename(wc) {
				return errCaseRenamePending
			}
			raw, err := json.Marshal(decision)
			if err != nil {
				return err
			}
			if err := atomicWriteStringInExistingDir(caseRenameIntentPath(wc), string(raw)); err != nil {
				return err
			}
			if !admit() || ctx.Err() != nil {
				return errors.Join(errors.ErrUnsupported, retireCaseRenameDecision(wc))
			}
			if _, err := c.RemoteTreeMove(ctx, m); errors.Is(err, client.ErrCommitNotSent) {
				return errors.Join(err, retireCaseRenameDecision(wc))
			}
			// Unknown outcomes are handled solely by inspecting the receipt.
		}
		if !admit() || ctx.Err() != nil {
			return errors.ErrUnsupported
		}
		if err := c.FinishCaseShadow(ctx, wc, decision.Selection, decision.Origin); err != nil {
			return err
		}
		rows, err := s.Cli.Status(ctx, wc, nil)
		if err != nil {
			return err
		}
		if err := s.writeStateString(filepath.Join(caseRenameStateDir(wc), "head.rev"), strconv.FormatInt(m.BaseRevision+1, 10)+"\n"); err != nil {
			return err
		}
		if err := retireCaseRenameDecision(wc); err != nil {
			return err
		}
		s.publishConflictCount(len(workingCopyConflictPaths(rows)))
		if s.OnHeadRevision != nil {
			s.OnHeadRevision(m.BaseRevision + 1)
		}
		result.State = "completed"
		return nil
	})
	if err != nil {
		if HasPendingCaseRename(wc) {
			s.Logger.Warnf("case rename outcome retained: %v", err)
			return result, nil
		}
		return nil, err
	}
	return result, nil
}

func (s *Service) validateCaseRenameDecision(d *caseRenameDecision) error {
	m := d.Selection.Move
	if d.Schema != caseRenameSchema || d.RepoID != s.repoID || d.ClientUUID != s.UUID || d.WC != s.wc ||
		d.RootID == "" || d.StateID == "" || m.RootURL != s.RepoURL || d.Origin < 1 || d.Origin > m.BaseRevision {
		return errors.New("filename decision does not belong to this working copy")
	}
	return client.ValidateRemoteTreeMove(m)
}

func withCaseRenameDirectories(wc, rootID, stateID string, fn func() error) error {
	_, err := receivedDirectoryIdentity(wc, rootID, func() error {
		_, err := receivedDirectoryIdentity(filepath.Join(wc, ".filees"), "", func() error {
			_, err := receivedDirectoryIdentity(caseRenameStateDir(wc), stateID, fn)
			return err
		})
		return err
	})
	return err
}

func caseRenameDirectoryIDs(wc string) (string, string, error) {
	root, err := receivedDirectoryIdentity(wc, "", nil)
	if err != nil || root == "absent" {
		return "", "", errors.New("working copy identity unavailable")
	}
	state, err := receivedDirectoryIdentity(caseRenameStateDir(wc), "", nil)
	if err != nil || state == "absent" {
		return "", "", errors.New("working copy state identity unavailable")
	}
	return root, state, nil
}

func readCaseRenameDecision(wc string) (*caseRenameDecision, error) {
	name := caseRenameIntentPath(wc)
	before, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Size() > 32768 {
		return nil, errors.New("unsafe filename decision journal")
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return nil, errors.New("filename decision journal changed")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 32769))
	if err != nil || len(raw) > 32768 {
		return nil, errors.New("invalid filename decision journal")
	}
	var d caseRenameDecision
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

func retireCaseRenameDecision(wc string) error {
	if err := os.Remove(caseRenameIntentPath(wc)); err != nil {
		return err
	}
	return durable.SyncDirectory(caseRenameStateDir(wc))
}
