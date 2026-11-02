package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"filees/internal/durable"
	"filees/internal/trash"
	"filees/internal/wcmove"
	"filees/pkg/client"
	"filees/pkg/clientprofile"
	"filees/pkg/clientview"
	"filees/pkg/commit"
	"filees/pkg/config"
	contract "filees/pkg/contract/v1"
	control "filees/pkg/control/v1"
	"filees/pkg/controlclient"
	"filees/pkg/errcat"
	"filees/pkg/localrepo"
	"filees/pkg/provisioning"
	"filees/pkg/recoverykit"
	hostruntime "filees/pkg/runtime"
	"filees/pkg/talk"
)

type daemonProvisioner struct {
	admission               *hostruntime.Admission
	local                   *localrepo.Store
	provisioning            *provisioning.Store
	mu                      sync.RWMutex
	detachMu                sync.Mutex
	localIntentMu           sync.Mutex // lifecycle intent admission versus explicit CFAPI actions
	crossMoveCleanupMu      sync.Mutex
	creationWaiters         atomic.Int32 // metadata observers yield to queued creation preparation
	conversionRoot          string
	conversionMu            sync.Mutex
	conversionJournals      map[string]*localrepo.ConversionJournal
	conversionControlMu     sync.Mutex
	conversionProgress      map[string]conversionObservation
	conversionChanged       func(string)
	newConversionEffects    func(localrepo.Record, localrepo.ConversionRecord) (conversionEffectsAdapter, error)
	conversionReady         func(localrepo.Record) bool // startup projection is not yet an authority decision
	detachAnchor            func(context.Context, localrepo.Record) error
	quiesceAnchor           func(context.Context, localrepo.Record) error
	traceAnchorRelocation   func(context.Context, localrepo.Record, string) // diagnostics only; cannot authorize or fail a move
	anchorChanged           func()                                          // wake provider reconciliation after move or rollback
	anchorEnabled           func(string) bool                               // immutable wiring; reads per-server durable preference
	projectAnchorWorkItem   func(context.Context, config.Repo, client.ProjectionRemoval) error
	completeAnchorWorkItems func(context.Context, config.Repo) error
	relocationCheck         func(localrepo.Record) error // fresh projected authority before queued execution
	moveWorkingCopy         func(string, string) error   // test seam; production uses os.Rename
	profiles                map[string]clientprofile.Profile
	queue                   chan string
	queued                  map[string]bool // deduplicate wakeups; durable journals remain authoritative
	attachments             chan<- provisionedAttachment
	newAttachmentSVN        func(clientprofile.Profile, string) attachmentSVN
	recoveryRegistry        recoverykit.Registry
	running                 map[string]provisionerOperation
	// importProgress is the last report of each initial publication in
	// flight, answered with repo.lifecycle_status; memory only, like the
	// progress of ordinary publications.
	importMu       sync.Mutex
	importProgress map[string]contract.PublishProgress
}

func (p *daemonProvisioner) setImportProgress(operationID string, progress provisioning.ImportProgress, startedAt string) {
	p.importMu.Lock()
	defer p.importMu.Unlock()
	if p.importProgress == nil {
		p.importProgress = map[string]contract.PublishProgress{}
	}
	p.importProgress[operationID] = contract.PublishProgress{FilesDone: progress.FilesDone, FilesTotal: progress.FilesTotal, BytesSent: progress.BytesSent, BytesTotal: progress.BytesTotal, StartedAt: startedAt}
}

func (p *daemonProvisioner) clearImportProgress(operationID string) {
	p.importMu.Lock()
	delete(p.importProgress, operationID)
	p.importMu.Unlock()
}

// ImportProgress answers the running initial publication of operationID.
func (p *daemonProvisioner) ImportProgress(operationID string) *contract.PublishProgress {
	p.importMu.Lock()
	defer p.importMu.Unlock()
	progress, ok := p.importProgress[operationID]
	if !ok {
		return nil
	}
	return &progress
}

type provisionerOperation struct {
	serverID, repoID string
	cancel           context.CancelFunc
	done             chan struct{}
}

// StopRepository cancels in-flight attach/relocate/reconcile work after the
// durable terminal fence is written. Queued work rechecks that same fence.
func (p *daemonProvisioner) StopRepository(ctx context.Context, serverID, repoID string) error {
	p.mu.Lock()
	var pending []chan struct{}
	for _, work := range p.running {
		if work.serverID == serverID && work.repoID == repoID {
			work.cancel()
			pending = append(pending, work.done)
		}
	}
	p.mu.Unlock()
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

type attachmentSVN interface {
	Checkout(context.Context, string, string) (string, error)
	GetInfo(context.Context, string) (string, error)
	Status(context.Context, string, []string) ([]client.StatusEntry, error)
}

type sparseAttachmentSVN interface {
	CheckoutDepthEmpty(context.Context, string, string) (string, error)
}

type depthAttachmentSVN interface {
	UpdateSetDepth(context.Context, string, string, string) (string, error)
}

// checkoutSparseAttachment starts a working copy from the unattached browser:
// an empty root, then the first chosen path with its parents. A resume never
// becomes a full checkout; it only brings the first path in again, which is a
// no-op when an interrupted attempt had already done it.
// isFileESControlPath reports a status entry for the working copy's own
// .filees directory, whether svn spelled it relative or absolute.
func isFileESControlPath(root, entry string) bool {
	rel := filepath.Clean(filepath.FromSlash(entry))
	if filepath.IsAbs(rel) {
		inside, err := filepath.Rel(root, rel)
		if err != nil {
			return false
		}
		rel = inside
	}
	return rel == ".filees" || strings.HasPrefix(rel, ".filees"+string(filepath.Separator))
}

func checkoutSparseAttachment(ctx context.Context, svn attachmentSVN, record localrepo.Record, root string, hadSVN bool) error {
	deepener, ok := svn.(depthAttachmentSVN)
	if !ok {
		return errors.New("SVN adapter cannot choose paths in a sparse working copy")
	}
	if !hadSVN {
		sparse, ok := svn.(sparseAttachmentSVN)
		if !ok {
			return errors.New("SVN adapter does not support sparse checkout")
		}
		if _, err := sparse.CheckoutDepthEmpty(ctx, record.RepoURL, root); err != nil {
			return err
		}
	}
	if record.SparsePath == "" {
		return nil
	}
	// The native helper deepens only a live FileES working copy (one with
	// .filees). The identity is written again after checkout anyway; writing
	// it first is what lets the first path arrive before supervision starts.
	if err := ensureWorkingCopyIdentity(root, expectedWorkingCopyIdentity(record.ServerID, record.RepoID, record.RepoURL)); err != nil {
		return err
	}
	_, err := deepener.UpdateSetDepth(ctx, root, record.SparsePath, "infinity")
	return err
}

type provisionedAttachment struct {
	Repo         config.Repo
	Quiesce      bool
	Detach       bool
	Result       chan error
	Conversion   *conversionQuiesceIntent // private, scoped proof for restart-safe quiescence
	RecoveryMove *localrepo.Record        // exact private durable intent, never supplied by IPC
}

func newDaemonProvisioner(local *localrepo.Store, store *provisioning.Store, profiles []clientprofile.Profile) *daemonProvisioner {
	p := &daemonProvisioner{local: local, provisioning: store, profiles: make(map[string]clientprofile.Profile), queue: make(chan string, 32)}
	p.conversionRoot = filepath.Join(filepath.Dir(clientprofile.DefaultRoot()), "wc-conversions")
	p.newAttachmentSVN = func(profile clientprofile.Profile, operationID string) attachmentSVN {
		return client.New(client.Options{SvnPath: "svn", NativeSVNPath: nativeSVNPath(), Timeout: profile.SVNTimeout(), LogScope: "svn:attachment:" + operationID, SSHIdentityFile: profile.IdentityFile, SSHKnownHosts: profile.KnownHosts, SSHPort: profile.SSHPort, SSHHostName: profile.Address})
	}
	for _, profile := range profiles {
		p.profiles[profile.ServerID] = profile
	}
	return p
}

func (p *daemonProvisioner) AddProfile(profile clientprofile.Profile) {
	p.mu.Lock()
	p.profiles[profile.ServerID] = profile
	p.mu.Unlock()
}

func (p *daemonProvisioner) RemoveProfile(serverID string) {
	p.mu.Lock()
	delete(p.profiles, serverID)
	for _, work := range p.running {
		if work.serverID == serverID {
			work.cancel()
		}
	}
	p.mu.Unlock()
}

func (p *daemonProvisioner) ClientID(serverID string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.profiles[serverID].ClientID
}

func (p *daemonProvisioner) Profile(serverID string) (clientprofile.Profile, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	profile, ok := p.profiles[serverID]
	return profile, ok
}

func (p *daemonProvisioner) Enqueue(operationID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.queued == nil {
		p.queued = make(map[string]bool)
	}
	if p.queued[operationID] {
		return
	}
	select {
	case p.queue <- operationID:
		p.queued[operationID] = true
	default:
		talk.With("provisioning").Warnf("queue full; operation %s remains durable for retry", operationID)
	}
}

func (p *daemonProvisioner) Run(ctx context.Context) {
	relocationRetry := time.NewTicker(2 * time.Second)
	defer relocationRetry.Stop()
	cleanupRetry := time.NewTicker(30 * time.Second)
	defer cleanupRetry.Stop()
	if !p.restoreOperations(ctx) {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-cleanupRetry.C:
			p.retryPendingCleanup(ctx)
			p.requeuePendingCreations()
		case <-relocationRetry.C:
			p.requeuePendingRelocations()
		case operationID := <-p.queue:
			p.mu.Lock()
			delete(p.queued, operationID)
			p.mu.Unlock()
			p.runOne(ctx, operationID)
		}
	}
}

// Restore owns one admission through reconciliation and attachment publication.
// Enqueued execution acquires its own admission later, never recursively here.
func (p *daemonProvisioner) restoreOperations(ctx context.Context) bool {
	release, err := p.admission.EnterContext(ctx)
	if err != nil {
		return false
	}
	defer release()
	provisionedActive := make(map[string]struct{})
	if operations, err := p.provisioning.List(); err != nil {
		talk.With("provisioning").Errorf("restore operations: %v", err)
	} else {
		for _, operation := range operations {
			if operation.State == provisioning.StateAbandoned {
				continue
			}
			if err := p.reconcileLocalBoundary(operation); err != nil {
				// An operation with no local lifecycle record at all is
				// orphaned, not broken: the repository finished its life and
				// its record went, while the provisioning journal entry that
				// describes how it was created stayed behind. There is nothing
				// to reconcile it with and nothing anybody can do about it.
				//
				// It was reported as an error on every single start, forever,
				// on the owner's machine - the same shape as A11 in the seam
				// register: a terminal condition landing in a branch that
				// repeats. A permanent false alarm at startup is worse than
				// silence, because it teaches the reader to skip the place
				// where the real failures appear.
				if errors.Is(err, os.ErrNotExist) {
					talk.With("provisioning:" + operation.OperationID).Infof(
						"wpis w dzienniku provisioningu nie ma odpowiednika w cyklu życia — repozytorium już nie istnieje, pomijam")
					continue
				}
				talk.With("provisioning:"+operation.OperationID).Errorf("reconcile local lifecycle: %v", err)
				continue
			}
			if operation.State == provisioning.StateActive && !operation.ArchivePending() {
				if record, ok := p.local.Get(operation.OperationID); ok {
					switch record.State {
					case localrepo.StateRelocating, localrepo.StateReconciling, localrepo.StateDetaching, localrepo.StateDeleting, localrepo.StateDetached, localrepo.StateDeleted:
						// The provisioning journal describes how this repository was
						// created, while the local lifecycle contains a newer intent.
						// Let the second pass resume or honour that intent instead of
						// publishing and then suppressing the stale active attachment.
						continue
					}
				}
				provisionedActive[operation.OperationID] = struct{}{}
				p.publishAttachment(ctx, operation)
				p.discardCompletedArchive(operation)
			} else {
				p.Enqueue(operation.OperationID)
			}
		}
	}
	for _, record := range p.local.List() {
		if record.RelocationQueued {
			p.Enqueue(record.OperationID)
		}
		if record.Purpose == clientview.PurposeUploadShelf && (record.ShelfFetch.State == "queued" || record.ShelfFetch.State == "running") {
			p.Enqueue(record.OperationID)
			continue
		}
		if _, published := provisionedActive[record.OperationID]; published {
			continue
		}
		if record.State == localrepo.StateAttaching {
			p.Enqueue(record.OperationID)
		} else if record.State == localrepo.StateRelocating || record.State == localrepo.StateReconciling {
			p.mu.RLock()
			profile, ok := p.profiles[record.ServerID]
			p.mu.RUnlock()
			if ok && !record.RelocationMoveExisting {
				p.publishLocalRecord(ctx, record, profile)
			}
			p.Enqueue(record.OperationID)
		} else if record.State == localrepo.StateDetaching || record.State == localrepo.StateDeleting {
			p.Enqueue(record.OperationID)
		} else if record.State == localrepo.StateAttached && record.RepoURL != "" {
			p.mu.RLock()
			profile, ok := p.profiles[record.ServerID]
			p.mu.RUnlock()
			if ok {
				p.publishLocalRecord(ctx, record, profile)
			}
		}
	}
	return true
}

func (p *daemonProvisioner) retryPendingCleanup(ctx context.Context) {
	release, err := p.admission.EnterContext(ctx)
	if err != nil {
		return
	}
	defer release()
	for _, record := range p.local.List() {
		if record.State == localrepo.StateAttached && record.RelocationCopyJournal != "" && !record.RemoteDeletionObserved {
			p.cleanupCrossVolumeMove(ctx, record)
			if record.Anchor {
				current, ok := p.local.Get(record.OperationID)
				if ok && current.RelocationCopyJournal == "" {
					p.mu.RLock()
					profile, found := p.profiles[current.ServerID]
					p.mu.RUnlock()
					if found {
						p.publishLocalRecord(ctx, current, profile)
					}
					if p.anchorChanged != nil {
						p.anchorChanged()
					}
				}
			}
		}
		if record.State == localrepo.StateDeleting && record.ServerDeleteCompleted && !record.LocalCleanupCompleted {
			p.retryLocalCleanup(ctx, record.OperationID)
		}
	}
}

func (p *daemonProvisioner) runOne(ctx context.Context, operationID string) {
	release, admissionErr := p.admission.EnterContext(ctx)
	if admissionErr != nil {
		return
	} // queued intent stays durable for recovery
	defer release()
	record, ok := p.local.Get(operationID)
	if !ok {
		talk.With("provisioning").Errorf("local lifecycle record %s is missing", operationID)
		return
	}
	if record.State == localrepo.StateAbandoned || record.RemoteDeletionObserved {
		return
	}
	if record.State == localrepo.StateDetached || record.State == localrepo.StateDeleted ||
		(record.State == localrepo.StateAttached && !record.RelocationQueued && record.ShelfFetch.State != "queued" && record.ShelfFetch.State != "running") {
		return // stale/duplicate wakeup is not a request to attach again
	}
	p.mu.Lock()
	if p.local.RemoteDeleted(record.ServerID, record.RepoID) {
		p.mu.Unlock()
		return
	}
	workCtx, cancel := context.WithCancel(ctx)
	work := provisionerOperation{serverID: record.ServerID, repoID: record.RepoID, cancel: cancel, done: make(chan struct{})}
	if p.running == nil {
		p.running = make(map[string]provisionerOperation)
	}
	p.running[operationID] = work
	p.mu.Unlock()
	defer func() {
		cancel()
		p.mu.Lock()
		delete(p.running, operationID)
		close(work.done)
		p.mu.Unlock()
	}()
	ctx = workCtx
	if record.ConversionID != "" {
		p.runConversion(ctx, operationID)
		return
	}
	if record.RelocationQueued {
		p.runQueuedRelocation(ctx, operationID)
		return
	}
	p.mu.RLock()
	profile, ok := p.profiles[record.ServerID]
	p.mu.RUnlock()
	if record.State == localrepo.StateDetaching || record.State == localrepo.StateDeleting {
		if record.State == localrepo.StateDeleting && !ok {
			cause := errors.New("activated client profile is unavailable")
			_, _ = p.local.RecordDetachError(operationID, cause)
			return
		}
		if _, err := p.runDetach(ctx, record, profile); err != nil {
			_, _ = p.local.RecordDetachError(operationID, err)
			talk.With("detach:"+operationID).Warnf("detach failed: %v", err)
		}
		return
	}
	if !ok {
		cause := errors.New("activated client profile is unavailable")
		if record.Purpose == clientview.PurposeUploadShelf && record.ShelfFetch.ID != "" {
			_, _ = p.local.SetShelfFetchState(operationID, record.ShelfFetch.ID, "failed", cause)
			return
		}
		switch record.State {
		case localrepo.StateRelocating:
			_, _ = p.local.FailRelocation(operationID, cause)
		case localrepo.StateReconciling:
			_, _ = p.local.FailReconcile(operationID, cause)
		default:
			_, _ = p.local.MarkError(operationID, cause)
		}
		return
	}
	if record.State == localrepo.StateRelocating {
		p.runRelocate(ctx, record, profile)
		return
	}
	if record.Purpose == clientview.PurposeUploadShelf && (record.ShelfFetch.State == "queued" || record.ShelfFetch.State == "running") {
		p.runShelfFetch(ctx, record, profile)
		return
	}
	if record.State == localrepo.StateReconciling {
		p.runReconcile(ctx, record, profile)
		return
	}
	if record.State == localrepo.StateRepositoryCreated && record.LastError != "" {
		// The server repository is durable, but the last import attempt ended
		// with a concrete error. Do not replay it blindly at every daemon
		// startup: a user-initiated retry through BeginCreate resumes this exact
		// operation, while the idle client stays truthful instead of appearing
		// permanently busy.
		talk.With("provisioning:"+operationID).Warnf("creation requires explicit retry: %s", record.LastError)
		return
	}
	// Only an explicit retry clears a failed import. A stale wakeup must not
	// erase a newer failure between the snapshot above and queued admission.
	if record.RepoID != "" && record.State != localrepo.StateRepositoryCreated {
		p.runAttach(ctx, record, profile)
		return
	}
	record, profile, err := p.prepareQueuedCreation(ctx, record.OperationID)
	if err != nil {
		if !errors.Is(err, errCreationIntentEnded) {
			p.recordCreateFailureContext(ctx, operationID, err)
		}
		return
	}
	if operation, err := p.provisioning.Get(operationID); err == nil && operation.ArchivePending() {
		if operation.ClientID != profile.ClientID {
			p.recordCreateFailure(operationID, errors.New("archive creation belongs to another activation"))
			return
		}
		if operation.Archive.Target != record.LocalPath {
			p.recordCreateFailure(operationID, errors.New("archive target does not match durable local intent"))
			return
		}
		if operation.Archive.LoadedUUID == "" {
			if _, err := provisioning.PreflightLocalPath(record.LocalPath, provisioning.LocalPathAttach, p.otherRoots(operationID)); err != nil {
				p.recordCreateFailure(operationID, err)
				return
			}
		}
		if _, err := p.provisioning.PrepareArchive(ctx, operationID); err != nil {
			p.recordCreateFailureContext(ctx, operationID, err)
			return
		}
	}
	// A replayed import must not reach SSH/SVN or read its credentials while
	// waiting for bytes that another provider does not hold locally. Already
	// published imports may still finish their server acknowledgement.
	if p.provisioning != nil {
		if operation, err := p.provisioning.Get(operationID); err == nil && operation.State != provisioning.StateInitialSnapshotPublished && operation.State != provisioning.StateActive {
			if err := provisioning.CheckInitialContent(record.LocalPath); err != nil {
				p.recordCreateFailure(operationID, err)
				return
			}
		}
	}
	controlTransport, err := controlclient.New(controlclient.Config{Address: profile.Address, Port: profile.SSHPort, IdentityFile: profile.IdentityFile, KnownHosts: profile.KnownHosts, Timeout: 30 * time.Second})
	if err != nil {
		_, _ = p.local.MarkError(operationID, err)
		return
	}
	svn := lifecycleSVN{
		Client: client.New(client.Options{SvnPath: "svn", NativeSVNPath: nativeSVNPath(), Timeout: profile.SVNTimeout(), LogScope: "svn:provisioning:" + operationID, SSHIdentityFile: profile.IdentityFile, SSHKnownHosts: profile.KnownHosts, SSHPort: profile.SSHPort, SSHHostName: profile.Address}),
		expected: func(repoURL, root string) (workingCopyIdentity, error) {
			op, err := p.provisioning.Get(operationID)
			if err != nil {
				return workingCopyIdentity{}, err
			}
			record, ok := p.local.Get(operationID)
			if !ok || record.ServerID != profile.ServerID || record.RepoID != op.RepoID || record.RepoURL != repoURL || op.RepoURL != repoURL || filepath.Clean(op.LocalPath) != filepath.Clean(root) || op.RepoID == "" {
				return workingCopyIdentity{}, errors.New("initial import does not match durable provisioning authority")
			}
			return expectedWorkingCopyIdentity(record.ServerID, op.RepoID, op.RepoURL), nil
		},
	}
	orchestrator := provisioning.Orchestrator{
		Store: p.provisioning, Control: controlTransport, SVN: svn,
		Limits: provisioning.ImportLimits{MaxBatchFiles: 100, MaxBatchBytes: 512 << 20},
		OnRepositoryReady: func(operation provisioning.Operation) error {
			_, err := p.local.MarkRepositoryCreated(operation.OperationID, operation.RepoID, operation.RepoURL)
			return err
		},
	}
	importStarted := time.Now().UTC().Format(time.RFC3339)
	orchestrator.OnImportProgress = func(progress provisioning.ImportProgress) {
		p.setImportProgress(operationID, progress, importStarted)
	}
	defer p.clearImportProgress(operationID)
	operation, err := orchestrator.RunCreate(ctx, operationID)
	if err != nil {
		p.recordCreateFailureContext(ctx, operationID, err)
		return
	}
	if operation.ArchivePending() {
		p.clearImportProgress(operationID)
		if err := p.finishArchiveCreation(ctx, operation, profile); err != nil {
			p.recordCreateFailureContext(ctx, operationID, err)
			return
		}
	}
	if _, err := p.local.MarkAttached(operationID, operation.RepoID); err != nil {
		talk.With("provisioning:"+operationID).Errorf("publish local attachment: %v", err)
		return
	}
	p.publishAttachment(ctx, operation)
	p.discardCompletedArchive(operation)
}

func (p *daemonProvisioner) discardCompletedArchive(operation provisioning.Operation) {
	if operation.Archive != nil {
		if err := p.provisioning.DiscardCompletedArchive(operation.OperationID); err != nil {
			talk.With("provisioning:"+operation.OperationID).Warnf("completed archive staging cleanup deferred: %v", err)
		}
	}
}

func (p *daemonProvisioner) recordCreateFailure(operationID string, cause error) {
	if durable, getErr := p.provisioning.Get(operationID); getErr == nil && durable.RepoID != "" {
		if _, boundaryErr := p.local.MarkRepositoryCreated(operationID, durable.RepoID, durable.RepoURL); boundaryErr != nil {
			// Keep ownership until the identified server boundary is durable;
			// never downgrade it to generic StateError and permit a second repo.
			talk.With("provisioning:"+operationID).Errorf("persist repository-created boundary after failure: %v", boundaryErr)
			return
		}
	}
	_, _ = p.local.MarkError(operationID, cause)
	talk.With("provisioning:"+operationID).Warnf("create failed: %v", cause)
}

func (p *daemonProvisioner) recordCreateFailureContext(ctx context.Context, operationID string, cause error) {
	if ctx.Err() != nil && errors.Is(cause, ctx.Err()) {
		// Shutdown is not a failed user intent. Leave the durable pending
		// boundary replayable at the next start rather than requiring retry.
		return
	}
	p.recordCreateFailure(operationID, cause)
}

// RepairLifecycle is the daemon-owned exit from a stuck local workflow. Retry
// requeues the same durable operation. Abandon closes only the local
// create/attach attempt; if the old working copy can be proven to belong to
// the same projected repository it is adopted instead of discarded.
func (p *daemonProvisioner) RepairLifecycle(ctx context.Context, operationID, strategy string) (localrepo.Record, error) {
	record, ok := p.local.Get(operationID)
	if !ok {
		return localrepo.Record{}, os.ErrNotExist
	}
	if strategy == "retry" {
		if record.State == localrepo.StateRepositoryCreated {
			return p.queueInitialImportRetry(ctx, record)
		}
		updated, err := p.local.Retry(operationID)
		if err != nil {
			return localrepo.Record{}, err
		}
		p.Enqueue(operationID)
		return updated, nil
	}
	if strategy != "abandon" {
		return localrepo.Record{}, errors.New("repository lifecycle repair strategy is invalid")
	}
	if err := ctx.Err(); err != nil {
		return localrepo.Record{}, err
	}
	if record.State == localrepo.StateAbandoned {
		return record, nil
	}

	var creationOperation *provisioning.Operation
	if record.State == localrepo.StateRepositoryCreated {
		if p.provisioning == nil {
			return localrepo.Record{}, errors.New("repository provisioning journal is unavailable")
		}
		operation, err := p.provisioning.Get(operationID)
		if err != nil {
			return localrepo.Record{}, fmt.Errorf("read repository provisioning journal: %w", err)
		}
		if operation.RepoID != record.RepoID || operation.RepoURL != record.RepoURL {
			return localrepo.Record{}, errors.New("repository provisioning journal does not match local lifecycle")
		}
		creationOperation = &operation
	}

	// A matching WC is stronger evidence than the failed workflow state. Keep
	// it and resume ordinary supervision; local modifications remain untouched.
	var adoptProfile clientprofile.Profile
	adoptExisting := false
	contentUnavailable := false
	if !record.Anchor {
		var fault errcat.Fault
		contentUnavailable = errors.As(provisioning.CheckInitialContent(record.LocalPath), &fault) && fault.Key == errcat.KeyInitialContentUnavailable
	}
	// An identified WC is not usable if another provider cannot supply its
	// bytes. Ending this attempt must leave it remote-only, not immediately
	// re-adopt the folder and re-enter the same failed initialization. Neither
	// the folder, .svn nor provider markers are modified here.
	archivePending := creationOperation != nil && creationOperation.ArchivePending()
	if record.RepoURL != "" && !contentUnavailable && !archivePending {
		if info, err := os.Stat(filepath.Join(record.LocalPath, ".svn")); err == nil && info.IsDir() {
			p.mu.RLock()
			profile, profileOK := p.profiles[record.ServerID]
			p.mu.RUnlock()
			if !profileOK || p.newAttachmentSVN == nil {
				return localrepo.Record{}, errors.New("activated client profile is unavailable for working-copy verification")
			}
			svn := p.newAttachmentSVN(profile, operationID)
			infoText, err := svn.GetInfo(ctx, record.LocalPath)
			if ctx.Err() != nil {
				return localrepo.Record{}, ctx.Err()
			}
			if err != nil && record.Anchor {
				return localrepo.Record{}, fmt.Errorf("verify existing anchor before repair: %w", err)
			}
			// An interrupted checkout may have .svn but no complete revision
			// receipt. That must forbid adoption, NOT trap a user ending the
			// failed local attempt. Abandon never changes these files or SVN.
			if err == nil && infoHasURL(infoText, record.RepoURL) {
				adoptExisting, adoptProfile = true, profile
			}
		}
	}
	// Persist the tombstone only after checking the known provisioning identity
	// and deciding whether the WC is proven adoptable. Unverified files stay
	// untouched. From here a crash is repaired by repeating "abandon": both
	// store mutations are idempotent and retry is explicitly refused.
	if creationOperation != nil && creationOperation.State != provisioning.StateAbandoned {
		if _, err := p.provisioning.AbandonInitialImport(operationID, record.RepoID); err != nil {
			return localrepo.Record{}, err
		}
	}
	if adoptExisting {
		updated, err := p.local.MarkAttached(operationID, record.RepoID)
		if err != nil {
			return localrepo.Record{}, err
		}
		p.publishLocalRecord(ctx, updated, adoptProfile)
		return updated, nil
	}
	return p.local.Abandon(operationID)
}

func (p *daemonProvisioner) reconcileLocalBoundary(operation provisioning.Operation) error {
	if operation.RepoID == "" {
		return nil
	}
	if record, ok := p.local.Get(operation.OperationID); ok && record.RepoID == operation.RepoID {
		switch record.State {
		case localrepo.StateRelocating, localrepo.StateReconciling, localrepo.StateDetaching, localrepo.StateDeleting, localrepo.StateDetached, localrepo.StateDeleted:
			// The provisioning journal proves the older create/initial-import
			// boundary. A later local lifecycle must never be rolled backward to
			// repository_created/attached during startup reconciliation.
			return nil
		}
	}
	if _, err := p.local.MarkRepositoryCreated(operation.OperationID, operation.RepoID, operation.RepoURL); err != nil {
		record, ok := p.local.Get(operation.OperationID)
		if !ok || record.State != localrepo.StateAttached || record.RepoID != operation.RepoID {
			return err
		}
	}
	if operation.State == provisioning.StateActive && !operation.ArchivePending() {
		if _, err := p.local.MarkAttached(operation.OperationID, operation.RepoID); err != nil {
			return err
		}
	}
	return nil
}

func (p *daemonProvisioner) runRelocate(ctx context.Context, record localrepo.Record, profile clientprofile.Profile) {
	if ctx.Err() != nil || record.ConversionID != "" {
		return
	}
	mode := provisioning.LocalPathAttach
	if record.RelocationAdoptExisting || (record.RelocationMoveExisting && movedRootPresent(record.PendingLocalPath)) {
		mode = provisioning.LocalPathAttachResume
	}
	check, err := provisioning.PreflightLocalPath(record.PendingLocalPath, mode, p.otherRoots(record.OperationID))
	if err == nil && check.CanonicalPath != record.PendingLocalPath {
		err = errors.New("relocation target location changed while queued")
	}
	if err != nil {
		if record.RelocationMoveExisting && !workingCopyRootPresent(record.LocalPath) {
			talk.With("relocation:"+record.OperationID).Errorf("moved working-copy target cannot be verified; pending intent preserved: %v", err)
			return
		}
		p.rollbackRelocation(ctx, record, profile, err)
		return
	}
	if record.RelocationMoveExisting && check.Exists && mode == provisioning.LocalPathAttach {
		p.rollbackRelocation(ctx, record, profile, errors.New("move destination must not exist"))
		return
	}
	if err := p.quiesceAttachment(ctx, record); err != nil {
		if p.deferQueuedRelocation(ctx, record, err) {
			return
		}
		if record.RelocationMoveExisting && !workingCopyRootPresent(record.LocalPath) {
			talk.With("relocation:"+record.OperationID).Errorf("cannot quiesce post-move attachment; pending intent preserved: %v", err)
			return
		}
		p.rollbackRelocation(ctx, record, profile, err)
		return
	}
	if record.Anchor {
		var err error
		if p.quiesceAnchor == nil {
			err = errors.New("Cloud Files provider drain is unavailable")
		} else {
			err = p.quiesceAnchor(ctx, record)
		}
		if err != nil {
			if p.deferQueuedRelocation(ctx, record, err) {
				return
			}
			p.rollbackRelocation(ctx, record, profile, fmt.Errorf("stop Cloud Files provider before relocation: %w", err))
			return
		}
	}
	if relocationMutationBlocked(record) {
		cause := commit.LocalMutationPendingError(record.LocalPath)
		if p.deferQueuedRelocation(ctx, record, cause) {
			return
		}
		p.rollbackRelocation(ctx, record, profile, cause)
		return
	}
	svn := p.newAttachmentSVN(profile, record.OperationID)
	if record.RelocationMoveExisting {
		p.runMoveExisting(ctx, record, profile, svn, check.CanonicalPath)
		return
	}
	if !record.RelocationAdoptExisting {
		if _, err := svn.Checkout(ctx, record.RepoURL, check.CanonicalPath); err != nil {
			p.rollbackRelocation(ctx, record, profile, fmt.Errorf("checkout relocated repository: %w", err))
			return
		}
	}
	info, err := svn.GetInfo(ctx, check.CanonicalPath)
	if err != nil || !infoHasURL(info, record.RepoURL) {
		if err == nil {
			err = errcat.New("repo.locate_other_repository", nil, errors.New("relocated working copy URL does not match projected repository"))
		}
		p.rollbackRelocation(ctx, record, profile, err)
		return
	}
	entries, err := svn.Status(ctx, check.CanonicalPath, nil)
	if err != nil {
		p.rollbackRelocation(ctx, record, profile, err)
		return
	}
	if !record.RelocationAdoptExisting {
		for _, entry := range entries {
			if entry.Item != "normal" && entry.Item != "none" && entry.Item != "external" {
				p.rollbackRelocation(ctx, record, profile, fmt.Errorf("relocated checkout is incomplete or modified at %s (%s)", entry.Path, entry.Item))
				return
			}
		}
	}
	if err := ensureWorkingCopyIdentity(check.CanonicalPath, expectedWorkingCopyIdentity(record.ServerID, record.RepoID, record.RepoURL)); err != nil {
		p.rollbackRelocation(ctx, record, profile, errcat.New("repo.locate_no_identity", nil, fmt.Errorf("validate working-copy identity: %w", err)))
		return
	}
	updated, err := p.local.CompleteRelocation(record.OperationID)
	if err != nil {
		p.rollbackRelocation(ctx, record, profile, err)
		return
	}
	p.publishLocalRecord(ctx, updated, profile)
	if p.anchorChanged != nil {
		p.anchorChanged()
	}
}

func movedRootPresent(root string) bool {
	info, err := os.Lstat(filepath.Join(root, ".svn"))
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func workingCopyRootPresent(root string) bool {
	info, err := os.Lstat(root)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

// runMoveExisting preserves local edits and .filees state. The durable
// relocating record is written before quiesce, so a restart can distinguish
// the pre-rename and post-rename positions without a second checkout.
func (p *daemonProvisioner) runMoveExisting(ctx context.Context, record localrepo.Record, profile clientprofile.Profile, svn attachmentSVN, target string) {
	var bindErr error
	record, bindErr = p.bindPublicationRelocation(record)
	if bindErr != nil {
		talk.With("relocation:"+record.OperationID).Errorf("publication relocation snapshot refused: %v", bindErr)
		return
	}
	if record.RelocationCopyJournal != "" {
		p.runCrossVolumeMove(ctx, record, profile, svn, target)
		return
	}
	source := record.LocalPath
	sourceInfo, sourceErr := os.Lstat(source)
	targetInfo, targetErr := os.Lstat(target)
	sourceExists := sourceErr == nil && sourceInfo.IsDir() && sourceInfo.Mode()&os.ModeSymlink == 0
	targetExists := targetErr == nil && targetInfo.IsDir() && targetInfo.Mode()&os.ModeSymlink == 0
	if sourceErr != nil && !errors.Is(sourceErr, os.ErrNotExist) || targetErr != nil && !errors.Is(targetErr, os.ErrNotExist) {
		p.rollbackRelocation(ctx, record, profile, fmt.Errorf("inspect moved working copy: source=%v target=%v", sourceErr, targetErr))
		return
	}
	if sourceExists == targetExists {
		// Both present is ambiguous; neither present has no recoverable copy.
		// Preserve the durable intent rather than reattaching a guessed path.
		talk.With("relocation:"+record.OperationID).Errorf("move requires exactly one working-copy root; source present=%v target present=%v", sourceExists, targetExists)
		return
	}
	expected := expectedWorkingCopyIdentity(record.ServerID, record.RepoID, record.RepoURL)
	current := source
	if targetExists {
		current = target
	}
	if err := validateWorkingCopyIdentity(current, expected); err != nil {
		talk.With("relocation:"+record.OperationID).Errorf("moved working-copy identity is uncertain: %v", err)
		return
	}
	info, err := svn.GetInfo(ctx, current)
	if err != nil || !infoHasURL(info, record.RepoURL) {
		talk.With("relocation:"+record.OperationID).Errorf("moved working-copy URL is uncertain: %v", err)
		return
	}
	if sourceExists {
		if record.Anchor && p.traceAnchorRelocation != nil {
			p.traceAnchorRelocation(ctx, record, "move_before")
		}
		rename := p.moveWorkingCopy
		if rename == nil {
			rename = os.Rename
		}
		if err := moveWorkingCopyWithRetry(ctx, source, target, rename); err != nil {
			if wcmove.IsCrossDevice(err) {
				if record.Anchor {
					if preErr := preflightAnchorRelocationMove(ctx, record); preErr != nil {
						p.rollbackRelocation(ctx, record, profile, preErr)
						return
					}
				}
				updated, saveErr := p.local.BeginRelocationCopy(record.OperationID)
				if saveErr != nil {
					talk.With("relocation:"+record.OperationID).Errorf("persist cross-volume intent: %v", saveErr)
					return
				}
				p.runCrossVolumeMove(ctx, updated, profile, svn, target)
				return
			}
			p.rollbackRelocation(ctx, record, profile, fmt.Errorf("move working copy within one volume: %w", err))
			return
		}
		if record.Anchor && p.traceAnchorRelocation != nil {
			p.traceAnchorRelocation(ctx, record, "move_after")
		}
	}
	if err := ensureWorkingCopyIdentity(target, expected); err != nil {
		talk.With("relocation:"+record.OperationID).Errorf("moved working-copy validation failed; pending intent preserved: %v", err)
		return
	}
	if record.PublicationRelocationProof != "" && !publicationRelocationAllowed(record, target) {
		talk.With("relocation:" + record.OperationID).Errorf("publication changed during move; pending intent retained")
		return
	}
	updated, err := p.local.CompleteRelocation(record.OperationID)
	if err != nil {
		talk.With("relocation:"+record.OperationID).Errorf("persist moved working-copy location: %v", err)
		return
	}
	p.publishLocalRecord(ctx, updated, profile)
	if p.anchorChanged != nil {
		p.anchorChanged()
	}
}

// moveWorkingCopyWithRetry bridges the short gap between a confirmed daemon
// quiesce and Windows releasing every incidental directory handle. Explorer,
// indexing and antivirus filters can keep the root non-renamable for a moment
// after FileES has closed its own guard. A bounded retry avoids turning that
// normal race into a failed durable relocation; a real ACL/open-file problem
// is still returned to the user after the deadline.
func moveWorkingCopyWithRetry(ctx context.Context, source, target string, rename func(string, string) error) error {
	if rename == nil {
		return errors.New("working-copy rename function is unavailable")
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var last error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if last = rename(source, target); last == nil {
			return nil
		}
		if wcmove.IsCrossDevice(last) {
			return last
		}
		select {
		case <-ctx.Done():
			return errors.Join(last, ctx.Err())
		case <-deadline.C:
			return last
		case <-ticker.C:
		}
	}
}

func (p *daemonProvisioner) quiesceAttachment(ctx context.Context, record localrepo.Record) error {
	if p.attachments == nil {
		return errors.New("repository supervisor attachment channel is unavailable")
	}
	result := make(chan error, 1)
	repo := config.Repo{ID: record.RepoID, ServerID: record.ServerID}
	request := provisionedAttachment{Repo: repo, Quiesce: true, Detach: record.State == localrepo.StateDetaching || record.State == localrepo.StateDeleting, Result: result}
	if record.RelocationPreserveRecovery {
		request.RecoveryMove = &record
	}
	if record.ConversionID != "" {
		request.Conversion = &conversionQuiesceIntent{record.OperationID, record.ConversionID, record.LocalPath, record.RepoURL}
	}
	select {
	case p.attachments <- request:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *daemonProvisioner) Detach(ctx context.Context, operationID string) (localrepo.Record, error) {
	record, ok := p.local.Get(operationID)
	if !ok {
		return localrepo.Record{}, os.ErrNotExist
	}
	profile, ok := p.Profile(record.ServerID)
	if record.State == localrepo.StateDeleting && !ok {
		return record, errors.New("activated client profile is unavailable")
	}
	return p.runDetach(ctx, record, profile)
}

func (p *daemonProvisioner) runDetach(ctx context.Context, record localrepo.Record, profile clientprofile.Profile) (localrepo.Record, error) {
	p.detachMu.Lock()
	defer p.detachMu.Unlock()

	current, ok := p.local.Get(record.OperationID)
	if !ok {
		return localrepo.Record{}, os.ErrNotExist
	}
	if current.State == localrepo.StateDetached || current.State == localrepo.StateDeleted {
		return current, nil
	}
	if current.State != localrepo.StateDetaching && current.State != localrepo.StateDeleting {
		return current, errors.New("repository detach is not in progress")
	}
	if current.LocalPath != "" && commit.HasPendingLocalMutation(current.LocalPath) {
		return current, commit.LocalMutationPendingError(current.LocalPath)
	}
	if err := p.quiesceAttachment(ctx, current); err != nil {
		return current, err
	}
	// A release may have begun while quiesce waited for the writer. Its
	// durable evidence must survive stopping the attachment, even in a
	// nocfapi build which cannot resume that operation itself.
	if current.LocalPath != "" && commit.HasPendingLocalMutation(current.LocalPath) {
		return current, commit.LocalMutationPendingError(current.LocalPath)
	}
	if current.Anchor {
		if p.detachAnchor == nil {
			return current, errors.New("Explorer anchor cleanup is unavailable; keep the folder and retry with the Cloud Files helper installed")
		}
		if err := p.detachAnchor(ctx, current); err != nil {
			return current, err
		}
	}
	if current.State == localrepo.StateDeleting && !current.ServerDeleteCompleted {
		deleted, err := p.deleteServerRepository(ctx, current, profile)
		if err != nil {
			return current, err
		}
		current, err = p.local.MarkServerDeleted(current.OperationID, deleted.RetainUntil)
		if err != nil {
			return current, err
		}
	}
	if current.State == localrepo.StateDetaching {
		if err := stripWorkingCopyMetadataWithRetry(ctx, current.LocalPath, current.DetachOperationID); err != nil {
			return current, err
		}
		// "Usuń również lokalny folder" (owner, 2026-09-28): only after the
		// metadata is gone, into the recycle bin, never deleted outright. A
		// refusal (the shell asked before destroying something it cannot
		// recycle, and the user declined) keeps the detachment open for a
		// retry and leaves an ordinary folder behind.
		if current.DeleteLocal {
			if err := trash.Move(current.LocalPath); err != nil {
				return current, fmt.Errorf("move the detached folder to the recycle bin: %w", err)
			}
		}
		return p.local.CompleteDetach(current.OperationID)
	}

	// Server deletion, archive issuance and local WC cleanup are separate
	// durable boundaries. A server that has not yet learned the recovery
	// ticket must not prevent FileES from removing an already-deleted WC's
	// administrative metadata, and a locked wc.db must not replay either
	// server-side operation.
	var pending []error
	if !current.LocalCleanupCompleted {
		if strings.TrimSpace(current.LocalPath) == "" {
			var err error
			current, err = p.local.MarkLocalCleanupCompleted(current.OperationID)
			if err != nil {
				pending = append(pending, err)
			}
		} else if err := stripWorkingCopyMetadataWithRetry(ctx, current.LocalPath, current.DetachOperationID); err != nil {
			pending = append(pending, err)
		} else {
			var err error
			current, err = p.local.MarkLocalCleanupCompleted(current.OperationID)
			if err != nil {
				pending = append(pending, err)
			}
		}
	}
	if !current.RecoveryPrepared {
		retainUntil, err := time.Parse(time.RFC3339Nano, current.RetainUntil)
		if err == nil && !time.Now().UTC().Before(retainUntil) {
			current, err = p.local.MarkRecoveryPrepared(current.OperationID, "")
			if err != nil {
				pending = append(pending, err)
			}
		} else {
			kitPath, prepareErr := p.prepareRepositoryRecovery(ctx, current, profile)
			if prepareErr != nil {
				pending = append(pending, fmt.Errorf("prepare repository archive download: %w", prepareErr))
			} else {
				current, err = p.local.MarkRecoveryPrepared(current.OperationID, kitPath)
				if err != nil {
					pending = append(pending, err)
				}
			}
		}
	}
	if current.RecoveryPrepared && current.LocalCleanupCompleted {
		completed, err := p.local.CompleteDetach(current.OperationID)
		if err != nil {
			pending = append(pending, err)
		} else {
			current = completed
		}
	}
	return current, errors.Join(pending...)
}

// retryLocalCleanup advances only the client-side deletion boundary. It is
// deliberately network-free: periodic retries must not spam an older worker
// with an unsupported recovery ticket or replay DELETE_REPOSITORY.
func (p *daemonProvisioner) retryLocalCleanup(ctx context.Context, operationID string) {
	p.detachMu.Lock()
	defer p.detachMu.Unlock()

	current, ok := p.local.Get(operationID)
	if !ok || current.State != localrepo.StateDeleting || !current.ServerDeleteCompleted || current.LocalCleanupCompleted {
		return
	}
	if strings.TrimSpace(current.LocalPath) == "" {
		updated, err := p.local.MarkLocalCleanupCompleted(operationID)
		if err != nil {
			talk.With("detach:"+operationID).Warnf("persist empty local cleanup receipt: %v", err)
			return
		}
		if updated.RecoveryPrepared {
			if _, err := p.local.CompleteDetach(operationID); err != nil {
				talk.With("detach:"+operationID).Warnf("complete remote repository deletion: %v", err)
			}
		}
		return
	}
	if err := stripWorkingCopyMetadataWithRetry(ctx, current.LocalPath, current.DetachOperationID); err != nil {
		_, _ = p.local.RecordDetachError(operationID, err)
		talk.With("detach:"+operationID).Warnf("local cleanup retry failed: %v", err)
		return
	}
	updated, err := p.local.MarkLocalCleanupCompleted(operationID)
	if err != nil {
		talk.With("detach:"+operationID).Warnf("persist local cleanup receipt: %v", err)
		return
	}
	if updated.RecoveryPrepared {
		if _, err := p.local.CompleteDetach(operationID); err != nil {
			talk.With("detach:"+operationID).Warnf("complete repository deletion: %v", err)
		}
	}
}

func (p *daemonProvisioner) deleteServerRepository(ctx context.Context, record localrepo.Record, profile clientprofile.Profile) (control.DeleteRepositoryResult, error) {
	transport, err := controlclient.New(controlclient.Config{
		Address: profile.Address, Port: profile.SSHPort, IdentityFile: profile.IdentityFile,
		KnownHosts: profile.KnownHosts, Timeout: 45 * time.Minute,
	})
	if err != nil {
		return control.DeleteRepositoryResult{}, err
	}
	requestID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(record.DetachOperationID+":delete-repository")).String()
	ticket, err := control.NewTicket(
		record.DetachOperationID, requestID, control.TicketDeleteRepository,
		profile.ClientID, control.DeleteRepositoryPayload{RepoID: record.RepoID}, time.Now(),
	)
	if err != nil {
		return control.DeleteRepositoryResult{}, err
	}
	result, err := controlclient.ResumeRepositoryDeletion(ctx, transport, ticket)
	if err != nil {
		return control.DeleteRepositoryResult{}, err
	}
	if result.Status != control.ResultOK {
		if result.Error == nil {
			return control.DeleteRepositoryResult{}, errors.New("server rejected repository deletion")
		}
		return control.DeleteRepositoryResult{}, fmt.Errorf("%s: %s", result.Error.Code, result.Error.Message)
	}
	var deleted control.DeleteRepositoryResult
	if err := control.DecodeResultPayload(result.Result, &deleted); err != nil {
		return control.DeleteRepositoryResult{}, err
	}
	return deleted, nil
}

func (p *daemonProvisioner) prepareRepositoryRecovery(ctx context.Context, record localrepo.Record, profile clientprofile.Profile) (string, error) {
	knownHostRaw, err := os.ReadFile(profile.KnownHosts)
	if err != nil || len(knownHostRaw) > 16<<10 {
		return "", errors.New("pinned server host key cannot be read")
	}
	if !filepath.IsAbs(p.recoveryRegistry.Root) {
		return "", errors.New("repository recovery registry is unavailable")
	}
	segment, err := serverPathSegment(record.ServerID)
	if err != nil {
		return "", err
	}
	kitPath := filepath.Join(p.recoveryRegistry.Root, "filees-recovery-"+segment+"-"+record.DetachOperationID+".fkr")
	draft, err := recoverykit.LoadDraft(kitPath)
	if errors.Is(err, os.ErrNotExist) {
		var publicKey string
		draft, publicKey, err = recoverykit.CreateUnboundDraft(recoveryProfileAddress(profile), strings.TrimSpace(string(knownHostRaw)), record.DetachOperationID)
		if err == nil {
			draft.PublicKey = strings.TrimSpace(publicKey)
			err = recoverykit.Store(kitPath, draft)
		}
	} else if err == nil && (draft.OperationID != record.DetachOperationID || draft.ServerAddress != recoveryProfileAddress(profile)) {
		err = errors.New("pending repository recovery kit does not match deletion operation")
	}
	if err != nil {
		return "", err
	}
	transport, err := realmRemovalTransport(profile)
	if err != nil {
		return "", err
	}
	requestID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(record.DetachOperationID+":prepare-repository-recovery")).String()
	ticket, err := control.NewTicket(record.DetachOperationID, requestID, control.TicketPrepareRepositoryRecovery, profile.ClientID, control.PrepareRepositoryRecoveryPayload{RepoID: record.RepoID, RecoveryPublicKey: strings.TrimSpace(draft.PublicKey)}, time.Now())
	if err != nil {
		return "", err
	}
	response, err := controlclient.ResumeRepositoryDeletion(ctx, transport, ticket)
	if err != nil {
		return "", err
	}
	if response.Status != control.ResultOK {
		return "", controlResultError(response)
	}
	var result control.PrepareRepositoryRecoveryResult
	if err := control.DecodeResultPayload(response.Result, &result); err != nil {
		return "", err
	}
	manifest := recoveryManifestFromControl(result.Manifest)
	if len(manifest.Archives) == 0 {
		_ = os.Remove(kitPath)
		return "", nil
	}
	finalKit, err := recoverykit.Finalize(draft, manifest)
	if err != nil {
		return "", err
	}
	if err := recoverykit.Store(kitPath, finalKit); err != nil {
		return "", err
	}
	if err := p.recoveryRegistry.Put(recoverykit.RegistryEntry{
		Schema: recoverykit.RegistrySchema, OperationID: record.DetachOperationID,
		ServerID: record.ServerID, ServerName: profile.DisplayName, KitPath: kitPath,
		ArchiveCount: len(manifest.Archives), DownloadUntil: manifest.DownloadUntil,
		AdminGraceUntil: manifest.AdminGraceUntil,
	}); err != nil {
		return "", err
	}
	return kitPath, nil
}

func stripWorkingCopyMetadataWithRetry(ctx context.Context, root, operationID string) error {
	var err error
	for _, delay := range []time.Duration{0, 250 * time.Millisecond, 750 * time.Millisecond} {
		if err := ctx.Err(); err != nil {
			return err
		}
		if delay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		err = stripWorkingCopyMetadata(root, operationID)
		if err == nil {
			return nil
		}
	}
	detail := err.Error()
	lower := strings.ToLower(detail)
	if strings.Contains(lower, "used by another process") || strings.Contains(lower, "being used by another process") {
		detail += "; close Explorer/TortoiseSVN windows using this folder — FileES will retry automatically"
	}
	return fmt.Errorf("local working-copy metadata cleanup is pending: %s", detail)
}

func stripWorkingCopyMetadata(root, operationID string) error {
	if root != "" && commit.HasPendingLocalMutation(root) {
		return commit.LocalMutationPendingError(root)
	}
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) || filepath.Dir(root) == root {
		return errors.New("refusing metadata cleanup outside a specific working-copy directory")
	}
	if userHome, err := os.UserHomeDir(); err == nil && filepath.Clean(userHome) == root {
		return errors.New("refusing metadata cleanup at the home directory")
	}
	if _, err := uuid.Parse(operationID); err != nil {
		return errors.New("repository detach operation ID must be UUID")
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		// The user may have removed or moved the local folder while the daemon
		// was offline. There is no metadata left at the path FileES owns, so the
		// local detach boundary is already satisfied.
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !filepath.IsAbs(root) || root == string(filepath.Separator) {
		return errors.New("working copy root must be an absolute real directory")
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	if filepath.Clean(resolved) != root && !(runtime.GOOS == "windows" && strings.EqualFold(filepath.Clean(resolved), root)) {
		return errors.New("working copy cleanup refuses a symlinked parent")
	}
	entries := []string{".svn", ".filees"}
	// Validate the complete mutation set before removing either metadata tree.
	// A hostile replacement of .filees must not leave a half-detached WC where
	// .svn was already removed.
	for _, entry := range entries {
		source := filepath.Join(root, entry)
		sourceInfo, err := os.Lstat(source)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !sourceInfo.IsDir() || sourceInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is not a real metadata directory", source)
		}
	}
	if err := unmarkManagedFolder(root); err != nil {
		return fmt.Errorf("restore ordinary folder icon: %w", err)
	}
	for _, entry := range entries {
		source := filepath.Join(root, entry)
		sourceInfo, err := os.Lstat(source)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !sourceInfo.IsDir() || sourceInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is not a real metadata directory", source)
		}
		if err := os.RemoveAll(source); err != nil {
			return err
		}
	}
	return durable.SyncDirectory(root)
}

// runReconcile handles StateReconciling: issue LOAD_REPOSITORY_DUMP, then
// replace the WC at record.LocalPath in place. Unlike runRelocate the target
// path is the same as the source, so this cannot use "build elsewhere, leave
// the old one alone until the very end" the same way relocate does for free
// - it builds the replacement in a temp sibling directory, verifies it, then
// does the same rename-aside/rename-in/remove-aside swap that
// internal/svnrotate uses server-side (LOAD_REPOSITORY_DUMP_CONCEPT.md §7).
func (p *daemonProvisioner) runReconcile(ctx context.Context, record localrepo.Record, profile clientprofile.Profile) {
	if err := p.quiesceAttachment(ctx, record); err != nil {
		p.rollbackReconcile(ctx, record, profile, err)
		return
	}
	loaded, err := p.issueLoadRepositoryDump(ctx, record, profile)
	if err != nil {
		p.rollbackReconcile(ctx, record, profile, err)
		return
	}

	svn := p.newAttachmentSVN(profile, record.ReconcileOperationID)

	// A crash between a successful swap and CompleteReconcile resumes here
	// with the same ReconcileOperationID: the ticket exchange above already
	// returned the same cached LoadRepositoryDumpResult from the server
	// (operation_id-keyed), and if LocalPath's own UUID already matches
	// NewUUID, the swap already happened - finish the bookkeeping instead
	// of checking out and swapping a second time.
	if info, err := svn.GetInfo(ctx, record.LocalPath); err == nil && infoHasUUID(info, loaded.NewUUID) {
		p.completeReconcile(ctx, record, profile)
		return
	}

	tempNew := record.LocalPath + ".filees-reconcile-" + record.ReconcileOperationID + "-new"
	if err := os.RemoveAll(tempNew); err != nil { // clean slate for a resumed attempt
		p.rollbackReconcile(ctx, record, profile, err)
		return
	}
	if _, err := svn.Checkout(ctx, record.RepoURL, tempNew); err != nil {
		os.RemoveAll(tempNew)
		p.rollbackReconcile(ctx, record, profile, fmt.Errorf("checkout reconciled repository: %w", err))
		return
	}
	info, err := svn.GetInfo(ctx, tempNew)
	if err != nil || !infoHasURL(info, record.RepoURL) || !infoHasUUID(info, loaded.NewUUID) {
		if err == nil {
			err = errors.New("reconciled working copy does not match the projected repository")
		}
		os.RemoveAll(tempNew)
		p.rollbackReconcile(ctx, record, profile, err)
		return
	}
	entries, err := svn.Status(ctx, tempNew, nil)
	if err != nil {
		os.RemoveAll(tempNew)
		p.rollbackReconcile(ctx, record, profile, err)
		return
	}
	for _, entry := range entries {
		if entry.Item != "normal" && entry.Item != "none" && entry.Item != "external" {
			os.RemoveAll(tempNew)
			p.rollbackReconcile(ctx, record, profile, fmt.Errorf("reconciled checkout is incomplete or modified at %s (%s)", entry.Path, entry.Item))
			return
		}
	}
	if ctx.Err() != nil || p.local.RemoteDeleted(record.ServerID, record.RepoID) {
		return
	}
	if err := swapReconciledWorkingCopy(record.LocalPath, tempNew, record.ReconcileOperationID); err != nil {
		p.rollbackReconcile(ctx, record, profile, err)
		return
	}
	p.completeReconcile(ctx, record, profile)
}

func (p *daemonProvisioner) completeReconcile(ctx context.Context, record localrepo.Record, profile clientprofile.Profile) {
	updated, err := p.local.CompleteReconcile(record.OperationID)
	if err != nil {
		talk.With("reconcile:"+record.OperationID).Errorf("persist reconcile completion: %v", err)
		return
	}
	p.publishLocalRecord(ctx, updated, profile)
}

// issueLoadRepositoryDump sends the LOAD_REPOSITORY_DUMP ticket, keyed on
// ReconcileOperationID so a resumed attempt after a restart replays the same
// operation instead of asking the server to do it again
// (LOAD_REPOSITORY_DUMP_CONCEPT.md §8).
func (p *daemonProvisioner) issueLoadRepositoryDump(ctx context.Context, record localrepo.Record, profile clientprofile.Profile) (control.LoadRepositoryDumpResult, error) {
	transport, err := controlclient.New(controlclient.Config{
		Address: profile.Address, Port: profile.SSHPort, IdentityFile: profile.IdentityFile,
		KnownHosts: profile.KnownHosts, Timeout: 45 * time.Minute,
	})
	if err != nil {
		return control.LoadRepositoryDumpResult{}, err
	}
	requestID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(record.ReconcileOperationID+":load-repository-dump")).String()
	ticket, err := control.NewTicket(
		record.ReconcileOperationID, requestID, control.TicketLoadRepositoryDump,
		profile.ClientID, control.LoadRepositoryDumpPayload{
			RepoID:                   record.RepoID,
			ApplyCurrentIgnorePolicy: record.LoadDumpApplyIgnorePolicy,
			KeepLastRevisions:        record.LoadDumpKeepLastRevisions,
		}, time.Now(),
	)
	if err != nil {
		return control.LoadRepositoryDumpResult{}, err
	}
	result, err := transport.Exchange(ctx, ticket)
	if err != nil {
		return control.LoadRepositoryDumpResult{}, err
	}
	if result.Status != control.ResultOK {
		if result.Error == nil {
			return control.LoadRepositoryDumpResult{}, errors.New("server rejected repository dump load")
		}
		return control.LoadRepositoryDumpResult{}, fmt.Errorf("%s: %s", result.Error.Code, result.Error.Message)
	}
	var loaded control.LoadRepositoryDumpResult
	if err := control.DecodeResultPayload(result.Result, &loaded); err != nil {
		return control.LoadRepositoryDumpResult{}, err
	}
	return loaded, nil
}

// swapReconciledWorkingCopy replaces root's content with newWC's in place,
// mirroring the build-elsewhere-then-swap discipline used everywhere else in
// FileES (ServerEffects.CreateFSFS, internal/svnrotate.LoadGeneration): move
// the stale content aside, install the new content, only then discard the
// old - so a failure of the second rename can still roll back to a working
// state instead of leaving root empty.
func swapReconciledWorkingCopy(root, newWC, operationID string) error {
	if !filepath.IsAbs(root) || !filepath.IsAbs(newWC) {
		return errors.New("reconcile swap paths must be absolute")
	}
	aside := root + ".filees-reconcile-" + operationID + "-old"
	if err := os.RemoveAll(aside); err != nil { // clean slate for a resumed attempt
		return err
	}
	if err := os.Rename(root, aside); err != nil {
		return fmt.Errorf("move stale working copy aside: %w", err)
	}
	if err := os.Rename(newWC, root); err != nil {
		if rerr := os.Rename(aside, root); rerr != nil {
			return fmt.Errorf("install reconciled working copy: %w (ROLLBACK FAILED, original working copy is at %s: %v)", err, aside, rerr)
		}
		return fmt.Errorf("install reconciled working copy: %w", err)
	}
	return os.RemoveAll(aside)
}

// infoHasUUID reports whether svn info output info carries "Repository
// UUID: want", mirroring infoHasURL's line-scan style.
func infoHasUUID(info, want string) bool {
	if want == "" {
		return false
	}
	for _, line := range strings.Split(strings.ReplaceAll(info, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, "Repository UUID:"); ok && strings.TrimSpace(rest) == want {
			return true
		}
	}
	return false
}

// rollbackReconcile is only safe to call before swapReconciledWorkingCopy
// has run: up to that point record.LocalPath is untouched, so returning to
// StateAttached and republishing the existing attachment is exactly as safe
// as rollbackRelocation's equivalent call.
func (p *daemonProvisioner) rollbackReconcile(ctx context.Context, record localrepo.Record, profile clientprofile.Profile, cause error) {
	if _, err := p.local.FailReconcile(record.OperationID, cause); err != nil {
		talk.With("reconcile:"+record.OperationID).Errorf("persist rollback: %v", err)
	}
	p.publishLocalRecord(ctx, record, profile)
	talk.With("reconcile:"+record.OperationID).Warnf("reconcile failed; old working copy left in place: %v", cause)
}

func (p *daemonProvisioner) rollbackRelocation(ctx context.Context, record localrepo.Record, profile clientprofile.Profile, cause error) {
	if record.RelocationCopyJournal != "" {
		_ = p.local.RecordRelocationCopyError(record.OperationID, cause)
		talk.With("relocation:"+record.OperationID).Errorf("cross-volume receipt retained; source runtime not guessed: %v", cause)
		return
	}
	if record.RelocationQueued && ctx.Err() != nil {
		return
	}
	if record.Anchor && p.traceAnchorRelocation != nil {
		p.traceAnchorRelocation(ctx, record, "rollback")
	}
	if _, err := p.local.FailRelocation(record.OperationID, cause); err != nil {
		talk.With("relocation:"+record.OperationID).Errorf("persist rollback: %v", err)
	}
	p.publishLocalRecord(ctx, record, profile)
	if p.anchorChanged != nil {
		p.anchorChanged()
	}
	talk.With("relocation:"+record.OperationID).Warnf("relocation failed; old runtime restored: %v", cause)
}

func (p *daemonProvisioner) runAttach(ctx context.Context, record localrepo.Record, profile clientprofile.Profile) {
	mode := provisioning.LocalPathAttach
	hadSVN := false
	if info, statErr := os.Stat(filepath.Join(record.LocalPath, ".svn")); statErr == nil && info.IsDir() {
		hadSVN = true
		mode = provisioning.LocalPathAttachResume
	}
	check, err := provisioning.PreflightLocalPath(record.LocalPath, mode, p.otherRoots(record.OperationID))
	if err != nil {
		p.failAttach(record.OperationID, err)
		return
	}
	svn := p.newAttachmentSVN(profile, record.OperationID)
	if hadSVN {
		if err := prepareLifecycleWC(ctx, svn, check.CanonicalPath, expectedWorkingCopyIdentity(record.ServerID, record.RepoID, record.RepoURL)); err != nil {
			p.failAttach(record.OperationID, err)
			return
		}
	}
	checkout := func() error {
		if record.Sparse {
			return checkoutSparseAttachment(ctx, svn, record, check.CanonicalPath, hadSVN)
		}
		if record.Purpose != clientview.PurposeUploadShelf {
			_, err := svn.Checkout(ctx, record.RepoURL, check.CanonicalPath)
			return err
		}
		if hadSVN {
			// The existing WC was identity-checked above. Never turn a sparse
			// resume into a full checkout or update.
			return nil
		}
		sparse, ok := svn.(sparseAttachmentSVN)
		if !ok {
			return errors.New("SVN adapter does not support sparse checkout")
		}
		_, err := sparse.CheckoutDepthEmpty(ctx, record.RepoURL, check.CanonicalPath)
		return err
	}
	if err := checkout(); err != nil {
		// A failed first checkout of an existing realm share leaves an
		// incomplete .svn admin area in an otherwise empty folder. Resume,
		// create, relocate and mobile pairing never take this path.
		if !hadSVN {
			discardFailedAttachMetadata(check.CanonicalPath)
		}
		p.failAttach(record.OperationID, fmt.Errorf("checkout shared repository: %w", err))
		return
	}
	info, err := svn.GetInfo(ctx, check.CanonicalPath)
	if err != nil || !infoHasURL(info, record.RepoURL) {
		if err == nil {
			err = errors.New("working copy URL does not match projected repository")
		}
		p.failAttach(record.OperationID, err)
		return
	}
	entries, err := svn.Status(ctx, check.CanonicalPath, nil)
	if err != nil {
		p.failAttach(record.OperationID, err)
		return
	}
	for _, entry := range entries {
		// A sparse attachment writes the working copy's identity before its
		// first path (the helper deepens only a live copy), so .filees is
		// already there. It is the daemon's own directory, never user work.
		if record.Sparse && isFileESControlPath(check.CanonicalPath, entry.Path) {
			continue
		}
		if entry.Item != "normal" && entry.Item != "none" && entry.Item != "external" {
			p.failAttach(record.OperationID, fmt.Errorf("checkout is incomplete or modified at %s (%s)", entry.Path, entry.Item))
			return
		}
	}
	if err := ensureWorkingCopyIdentity(check.CanonicalPath, expectedWorkingCopyIdentity(record.ServerID, record.RepoID, record.RepoURL)); err != nil {
		p.failAttach(record.OperationID, err)
		return
	}
	if _, err := p.local.MarkAttached(record.OperationID, record.RepoID); err != nil {
		p.failAttach(record.OperationID, err)
		return
	}
	p.publishLocalRecord(ctx, record, profile)
}

func (p *daemonProvisioner) failAttach(operationID string, err error) {
	_, _ = p.local.MarkError(operationID, err)
	talk.With("attachment:"+operationID).Warnf("attachment failed: %v", err)
}

// discardFailedAttachMetadata removes only the .svn admin area left by a
// first checkout that failed while pairing a local folder onto an existing
// realm share. It never deletes user files and is never used on resume.
func discardFailedAttachMetadata(root string) {
	if root == "" {
		return
	}
	_ = os.RemoveAll(filepath.Join(root, ".svn"))
}

func (p *daemonProvisioner) otherRoots(operationID string) []string {
	var roots []string
	for _, record := range p.local.List() {
		if record.OperationID != operationID && record.State != localrepo.StateDetached && record.State != localrepo.StateDeleted && record.State != localrepo.StateError && record.State != localrepo.StateAbandoned {
			// A remote-only deletion has no root. repositoryLifecycleService
			// learned this in r1295; this second copy of the list did not, so a
			// pathless record still made every attach fail with
			// `existing repository root must be absolute: ""` (owner's machine,
			// 2026-09-23).
			if record.LocalPath == "" {
				continue
			}
			roots = append(roots, record.LocalPath)
			if record.PendingLocalPath != "" {
				roots = append(roots, record.PendingLocalPath)
			}
		}
	}
	return roots
}

func infoHasURL(info, want string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(info, "\r\n", "\n"), "\n") {
		if strings.TrimRight(strings.TrimSpace(strings.TrimPrefix(line, "URL:")), "/") == strings.TrimRight(want, "/") && strings.HasPrefix(strings.TrimSpace(line), "URL:") {
			return true
		}
	}
	return false
}

func (p *daemonProvisioner) publishAttachment(ctx context.Context, operation provisioning.Operation) {
	if p.attachments == nil {
		return
	}
	record, ok := p.local.Get(operation.OperationID)
	if !ok || record.State != localrepo.StateAttached || record.RepoID != operation.RepoID {
		return
	}
	p.mu.RLock()
	profile, ok := p.profiles[record.ServerID]
	p.mu.RUnlock()
	if ok {
		// The lifecycle owns the current path AND its sparse/anchor mode after
		// relocation or conversion. The older create journal cannot revive a
		// converted point as an ordinary full read-write copy on restart.
		p.publishLocalRecord(ctx, record, profile)
	}
}

func (p *daemonProvisioner) publishLocalRecord(ctx context.Context, record localrepo.Record, profile clientprofile.Profile) {
	if record.Anchor && p.local != nil {
		// Re-read after cleanup: the caller may still hold the activation image
		// with a pending journal, or startup may race the cleanup retry.
		current, ok := p.local.Get(record.OperationID)
		if !ok || current.RelocationCopyJournal != "" {
			return
		}
		record = current
	}
	if record.Anchor && record.RelocationCopyJournal != "" {
		return
	}
	if p.attachments == nil {
		return
	}
	repo := config.Repo{ID: record.RepoID, RepoURL: record.RepoURL, LocalPath: record.LocalPath, SSHIdentityFile: profile.IdentityFile, SSHKnownHosts: profile.KnownHosts, SSHHostName: profile.Address, SSHPort: profile.SSHPort, SessionTimeout: profile.SVNTimeout(), ServerID: profile.ServerID, ServerDisplayName: profile.DisplayName, ClientRole: "normal", Access: record.Access, Purpose: record.Purpose, Sparse: record.Sparse}
	repo.Anchor = record.Anchor
	select {
	case p.attachments <- provisionedAttachment{Repo: repo}:
	case <-ctx.Done():
	}
}
