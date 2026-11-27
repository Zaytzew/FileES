package ipcserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"filees/internal/snapshotfile"
	"filees/pkg/client"
	"filees/pkg/commit"
	contract "filees/pkg/contract/v1"
	"filees/pkg/errmap"
	"filees/pkg/watcher"
)

// RepoState holds the live runtime state of one repo, updated by the daemon.
// All fields are protected by mu; use the Set* methods from any goroutine.
type RepoState struct {
	workingCopyRecovery *contract.WorkingCopyRecoveryStatus
	mu                  sync.RWMutex

	server               *Server // for auto-emitting state-change events
	id                   string
	url                  string
	localPath            string
	serverID             string
	access               string
	displayName          string
	attached             bool
	ownerRealmID         string
	attachmentPolicy     string
	editingPolicy        string
	purpose              string
	parentRepoID         string
	projectedState       string
	serverDeleted        bool
	localCopyPreserved   bool
	localCopyStatus      string
	localCleanupPending  bool
	retainUntil          string
	recoveryOperationID  string
	recoveryAvailable    bool
	recoveryPending      bool
	cleanupError         string
	lifecycleOperationID string
	lifecycleError       string
	canRetryLifecycle    bool
	canAbandonLifecycle  bool

	lifecycleRepairGeneration uint64
	anchorActivity            uint64 // private scheduling hint; never publication or cleanliness proof

	state              string // contract.State*
	connectivity       string // contract.Conn*
	headRev            int64  // display projection; may fall back to a local revision
	observedHead       int64
	headObserved       bool
	conflicts          int
	unportable         []contract.UnportableName
	renameUnportableFn func(rel, newName string) error
	lastSyncAt         time.Time
	currentOp          *string
	cycle              contract.CycleStatus
	publishProgress    *contract.PublishProgress
	reconcileProgress  *contract.ReconcileProgress
	passportIssues     []contract.PassportIssue
	anchorBlocksFn     func() []contract.AnchorDownloadBlock
	anchorDamageFn     func() *contract.AnchorDamage
	anchorRuntimeFn    func() *contract.AnchorRuntimeStatus

	// SVN operation funcs wired by main.go; nil until SetLockFuncs is called.
	lockFn                   func(ctx context.Context, paths []string) (string, error)
	unlockFn                 func(ctx context.Context, paths []string) (string, error)
	reservationListFn        func(ctx context.Context) (ReservationSnapshot, error)
	reservationReleaseFn     func(ctx context.Context, path, expectedToken string, confirmRisk bool) error
	recoveryStatsFn          func() contract.RecoveryStats
	workingCopySizeFn        func() (int64, bool)
	changeStormFn            func() *contract.ChangeStormStatus
	publishFn                func(ctx context.Context, comment string) (int64, error)
	depthFn                  func(ctx context.Context, rel, depth string) error
	adoptFn                  func(ctx context.Context, rel string, revision int64) error
	localStatusFn            func(context.Context, []string, func([]client.StatusEntry) error) error
	localSubtreeStatusFn     func(context.Context, []string, func([]client.StatusEntry) error) error
	localMetadataGuardFn     func(context.Context, func() error) error
	recoveryResolutionFn     func(context.Context, func() error, []string) error
	fileReleaseFn            func(context.Context, string, bool, func() error, func() error) error
	treeMutationFn           func(context.Context, string, string, *watcher.TreeMoveSnapshot, func(*watcher.TreeMoveSnapshot) error, func() error) error
	fileDeleteFn             func(context.Context, string, *watcher.FileDeleteSnapshot, func(*watcher.FileDeleteSnapshot) error, func() error) error
	sparse                   bool
	intentPlanFn             func(context.Context) (*contract.IntentPlan, error)
	intentApplyFn            func(context.Context, string, string) (*contract.IntentApplyResult, error)
	conflictReviewFn         func(context.Context) (*contract.ConflictReview, error)
	caseRenameFn             func(context.Context, contract.CaseRenameRequest, func() bool) (*contract.CaseRenameResult, error)
	commitRecoveryRequiredFn func() bool
	commitRecoveryPlanFn     func(context.Context) (*contract.CommitRecoveryPlan, error)
	commitRecoveryApplyFn    func(context.Context, string, string) (*contract.CommitRecoveryApplyResult, error)
	noticeListFn             func() ([]contract.Notice, error)
	noticeAckFn              func(id string) error
}

func (rs *RepoState) SetChangeStormFunc(fn func() *contract.ChangeStormStatus) {
	rs.mu.Lock()
	rs.changeStormFn = fn
	rs.mu.Unlock()
}

func (rs *RepoState) ServerID() string {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return rs.serverID
}

// SetProjection refreshes server-owned presentation and authorization fields
// while preserving local runtime counters and callbacks.
func (rs *RepoState) SetProjection(url, access string) {
	rs.mu.Lock()
	rs.url = url
	rs.access = access
	rs.mu.Unlock()
}

// SetEditingPolicy records the projected repository-wide editing policy so
// status can explain read-only files instead of leaving them unexplained. It
// is separate from SetProjectedMetadata to keep that already long positional
// signature from growing another string nobody can tell apart at a call site.
func (rs *RepoState) SetEditingPolicy(policy string) {
	rs.mu.Lock()
	rs.editingPolicy = policy
	rs.mu.Unlock()
}

// SetSparse records that the attached working copy holds only chosen paths.
func (rs *RepoState) SetSparse(sparse bool) {
	rs.mu.Lock()
	rs.sparse = sparse
	rs.mu.Unlock()
}

// SetDepthFunc installs the running commit service's depth change, which runs
// under that service's working-copy operation lock. nil while not running.
func (rs *RepoState) SetDepthFunc(fn func(ctx context.Context, rel, depth string) error) {
	rs.mu.Lock()
	rs.depthFn = fn
	rs.mu.Unlock()
}

// SetAdoptFunc installs the running commit service's adopting update (the
// Explorer anchor's half of materialization). nil while not running.
func (rs *RepoState) SetAdoptFunc(fn func(ctx context.Context, rel string, revision int64) error) {
	rs.mu.Lock()
	rs.adoptFn = fn
	rs.mu.Unlock()
}

// Adopt takes one path into the attached working copy at a pinned revision,
// adopting the file already on disk.
func (rs *RepoState) Adopt(ctx context.Context, rel string, revision int64) error {
	rs.mu.RLock()
	fn := rs.adoptFn
	rs.mu.RUnlock()
	if fn == nil {
		return ErrDepthUnavailable
	}
	return fn(ctx, rel, revision)
}

// SetLocalStatusFunc wires only the daemon's CFAPI observer. This callback is
// not exposed as a request, capability or new external protocol endpoint.
func (rs *RepoState) SetLocalStatusFunc(fn func(context.Context, []string, func([]client.StatusEntry) error) error) {
	rs.mu.Lock()
	rs.localStatusFn = fn
	rs.mu.Unlock()
}

func (rs *RepoState) WithLocalStatus(ctx context.Context, paths []string, confirm func([]client.StatusEntry) error) error {
	rs.mu.RLock()
	fn := rs.localStatusFn
	rs.mu.RUnlock()
	if fn == nil {
		return ErrDepthUnavailable
	}
	return fn(ctx, paths, confirm)
}

// Internal observer only, not an IPC capability or server command.
func (rs *RepoState) SetLocalMetadataGuardFunc(fn func(context.Context, func() error) error) {
	rs.mu.Lock()
	rs.localMetadataGuardFn = fn
	if fn == nil {
		rs.recoveryResolutionFn = nil
	}
	rs.mu.Unlock()
}
func (rs *RepoState) WithLocalMetadataGuard(ctx context.Context, operation func() error) error {
	rs.mu.RLock()
	fn := rs.localMetadataGuardFn
	rs.mu.RUnlock()
	if fn == nil {
		return ErrDepthUnavailable
	}
	return fn(ctx, operation)
}

func (rs *RepoState) SetRecoveryResolutionFunc(fn func(context.Context, func() error, []string) error) {
	rs.mu.Lock()
	rs.recoveryResolutionFn = fn
	rs.mu.Unlock()
}

func (rs *RepoState) WithRecoveryResolution(ctx context.Context, operation func() error, paths ...string) error {
	rs.mu.RLock()
	fn := rs.recoveryResolutionFn
	rs.mu.RUnlock()
	if fn == nil {
		return ErrDepthUnavailable
	}
	return fn(ctx, operation, paths)
}

// Internal recursive observer only, not an IPC capability or server command.
func (rs *RepoState) SetLocalSubtreeStatusFunc(fn func(context.Context, []string, func([]client.StatusEntry) error) error) {
	rs.mu.Lock()
	rs.localSubtreeStatusFn = fn
	rs.mu.Unlock()
}
func (rs *RepoState) WithLocalSubtreeStatus(ctx context.Context, rel []string, confirm func([]client.StatusEntry) error) error {
	rs.mu.RLock()
	fn := rs.localSubtreeStatusFn
	rs.mu.RUnlock()
	if fn == nil {
		return ErrDepthUnavailable
	}
	return fn(ctx, rel, confirm)
}

// ErrDepthUnavailable: the repository has no running working copy to deepen.
var ErrDepthUnavailable = errors.New("working copy is not running")

// SetDepth deepens the attached working copy through its commit service.
func (rs *RepoState) SetDepth(ctx context.Context, rel, depth string) error {
	rs.mu.RLock()
	fn := rs.depthFn
	rs.mu.RUnlock()
	if fn == nil {
		return ErrDepthUnavailable
	}
	return fn(ctx, rel, depth)
}

func (rs *RepoState) SetPurpose(purpose string) {
	rs.mu.Lock()
	rs.purpose = purpose
	rs.mu.Unlock()
}

func (rs *RepoState) SetParentRepoID(id string) {
	rs.mu.Lock()
	rs.parentRepoID = id
	rs.mu.Unlock()
}

func (rs *RepoState) SetProjectedMetadata(displayName, url, access, projectedState, ownerRealmID, attachmentPolicy string, attached bool) {
	rs.mu.Lock()
	rs.displayName = displayName
	rs.url = url
	rs.access = access
	rs.attached = attached
	rs.ownerRealmID = ownerRealmID
	if attachmentPolicy == "" {
		attachmentPolicy = "optional"
	}
	rs.attachmentPolicy = attachmentPolicy
	rs.projectedState = projectedState
	if !attached {
		rs.passportIssues = nil
		rs.localPath = ""
		rs.currentOp = nil
		rs.lockFn = nil
		rs.unlockFn = nil
		rs.reservationReleaseFn = nil
	}
	if projectedState != "active" {
		rs.state = projectedState
	} else if !attached {
		if attachmentPolicy == "required" {
			rs.state = contract.StatePolicyPending
		} else {
			rs.state = contract.StateUnattached
		}
	}
	rs.mu.Unlock()
}

// SetPendingLocalPath exposes a daemon-owned local folder while repository
// creation is still importing its initial snapshot. It deliberately does not
// mark the repository attached: no working-copy runtime or mutation actions
// may start before INITIAL_COMMIT succeeds.
func (rs *RepoState) SetPendingLocalPath(localPath string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.attached {
		return
	}
	rs.localPath = localPath
}

func (rs *RepoState) SetDeletionMetadata(serverDeleted, cleanupPending bool, retainUntil, recoveryOperationID string, recoveryAvailable, recoveryPending bool, cleanupError string) {
	rs.mu.Lock()
	rs.serverDeleted = serverDeleted
	rs.localCleanupPending = cleanupPending
	rs.retainUntil = retainUntil
	rs.recoveryOperationID = recoveryOperationID
	rs.recoveryAvailable = recoveryAvailable
	rs.recoveryPending = recoveryPending
	rs.cleanupError = cleanupError
	rs.mu.Unlock()
}

func (rs *RepoState) SetLifecycleRepairMetadata(operationID, lifecycleError string, canRetry, canAbandon bool) {
	rs.mu.Lock()
	rs.lifecycleRepairGeneration++
	rs.lifecycleOperationID = operationID
	rs.lifecycleError = lifecycleError
	rs.canRetryLifecycle = canRetry
	rs.canAbandonLifecycle = canAbandon
	rs.mu.Unlock()
}

// Claim exactly the offer checked by the handler. A concurrent request or
// newer lifecycle projection must not turn the same confirmation into two jobs.
func (rs *RepoState) beginLifecycleRepair(before contract.RepoSummary) (uint64, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.lifecycleOperationID != before.LifecycleOperationID || rs.lifecycleError != before.LifecycleError ||
		rs.canRetryLifecycle != before.CanRetryLifecycle || rs.canAbandonLifecycle != before.CanAbandonLifecycle {
		return 0, false
	}
	rs.lifecycleRepairGeneration++
	rs.lifecycleError, rs.canRetryLifecycle, rs.canAbandonLifecycle = "", false, false
	return rs.lifecycleRepairGeneration, true
}

// Only this request's still-current in-progress projection may be restored or
// cleared. Even an identical intervening projection invalidates the receipt.
func (rs *RepoState) finishLifecycleRepair(generation uint64, previous *contract.RepoSummary) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.lifecycleRepairGeneration != generation {
		return false
	}
	rs.lifecycleRepairGeneration++
	if previous == nil {
		rs.lifecycleOperationID, rs.lifecycleError, rs.canRetryLifecycle, rs.canAbandonLifecycle = "", "", false, false
	} else {
		rs.lifecycleOperationID, rs.lifecycleError = previous.LifecycleOperationID, previous.LifecycleError
		rs.canRetryLifecycle, rs.canAbandonLifecycle = previous.CanRetryLifecycle, previous.CanAbandonLifecycle
	}
	return true
}

func (rs *RepoState) markDetached() {
	rs.mu.Lock()
	rs.attached = false
	rs.localPath = ""
	rs.currentOp = nil
	rs.lockFn = nil
	rs.unlockFn = nil
	rs.reservationReleaseFn = nil
	if rs.attachmentPolicy == "required" {
		rs.state = contract.StatePolicyPending
	} else {
		rs.state = contract.StateUnattached
	}
	rs.mu.Unlock()
}

func (rs *RepoState) ProjectedState() string {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return rs.projectedState
}

// SetState transitions the repo to a new state constant (contract.State*).
// Emits EvRepoStateChanged if the state actually changed.
func (rs *RepoState) SetState(newState string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	old := rs.state
	if old == newState {
		return
	}
	rs.state = newState
	if rs.server != nil {
		// Publish before releasing mu so concurrent transitions are emitted in
		// the same causal order in which they mutate rs.state.
		rs.server.Emit(rs.server.NewRepoEvent(rs.id, contract.EvRepoStateChanged,
			contract.RepoStateChangedPayload{OldState: old, NewState: newState}))
	}
}

// SetConnectivity sets the connectivity label ("online" or "offline").
func (rs *RepoState) SetConnectivity(c string) {
	rs.mu.Lock()
	rs.connectivity = c
	rs.mu.Unlock()
}

// SetHeadRev records the latest HEAD revision seen by the poller.
func (rs *RepoState) SetHeadRev(rev int64) {
	rs.mu.Lock()
	rs.headRev = rev
	rs.mu.Unlock()
}

// SetObservedHeadRevision records only a successful remote HEAD read.
func (rs *RepoState) SetObservedHeadRevision(rev int64) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.observedHead, rs.headObserved = rev, true
}

// NoteAnchorActivity coalesces watcher deliveries and completed hydrations.
// Do not emit a GUI event: an observer will recheck the actual filesystem.
func (rs *RepoState) NoteAnchorActivity() {
	rs.mu.Lock()
	rs.anchorActivity++
	rs.mu.Unlock()
}

func (rs *RepoState) AnchorActivity() uint64 {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return rs.anchorActivity
}

// ObservedHeadRevision returns the poller's observation, never Snapshot's
// local-revision fallback. Offline knowledge is retained but is not a fresh
// remote observation. This is metadata scheduling, not write authorization.
func (rs *RepoState) ObservedHeadRevision() (revision int64, online, known bool) {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return rs.observedHead, rs.connectivity == contract.ConnOnline, rs.headObserved
}

// SetConflicts records the number of unresolved conflicts.
func (rs *RepoState) SetConflicts(n int) {
	rs.mu.Lock()
	rs.conflicts = n
	rs.mu.Unlock()
}

// SetUnportableNames records the objects FileES is declining to take under
// control. The daemon recomputes this from the working copy, so a shorter list
// means the cause is gone, not that anybody dismissed anything.
func (rs *RepoState) SetUnportableNames(names []contract.UnportableName) {
	rs.mu.Lock()
	rs.unportable = append(rs.unportable[:0:0], names...)
	rs.mu.Unlock()
}

// SetLastSyncAt records the time of the last successful sync.
func (rs *RepoState) SetLastSyncAt(t time.Time) {
	rs.mu.Lock()
	rs.lastSyncAt = t
	rs.mu.Unlock()
}

// SetCurrentOp sets a short description of the in-progress operation, or nil.
func (rs *RepoState) SetCurrentOp(op *string) {
	rs.mu.Lock()
	if op == nil {
		rs.currentOp = nil
	} else {
		value := *op
		rs.currentOp = &value
	}
	rs.mu.Unlock()
}

// SetCycle records the daemon-owned runtime cadence and emits an invalidation
// event so subscribers can refresh it without inventing a local scheduler.
func (rs *RepoState) SetCycle(cycle contract.CycleStatus) {
	rs.mu.Lock()
	changed := rs.cycle != cycle
	rs.cycle = cycle
	srv := rs.server
	id := rs.id
	rs.mu.Unlock()
	if changed && srv != nil {
		srv.Emit(srv.NewRepoEvent(id, contract.EvRepoCycleChanged, cycle))
	}
}

// SetPublishProgress records the publication running now (nil when it ends)
// and tells subscribers, so the interface can show how far it has got.
func (rs *RepoState) SetPublishProgress(progress *contract.PublishProgress) {
	rs.mu.Lock()
	if progress != nil {
		copied := *progress
		progress = &copied
	}
	changed := (rs.publishProgress == nil) != (progress == nil) || (progress != nil && *rs.publishProgress != *progress)
	rs.publishProgress = progress
	srv := rs.server
	id := rs.id
	rs.mu.Unlock()
	if changed && srv != nil {
		srv.Emit(srv.NewRepoEvent(id, contract.EvSyncProgress, progress))
	}
}

// SetReconcileProgress publishes a copied, transient metadata preparation counter.
func (rs *RepoState) SetReconcileProgress(progress *contract.ReconcileProgress) {
	rs.mu.Lock()
	if progress != nil {
		copy := *progress
		progress = &copy
	}
	rs.reconcileProgress = progress
	srv, id := rs.server, rs.id
	rs.mu.Unlock()
	if srv != nil {
		srv.Emit(srv.NewRepoEvent(id, contract.EvSyncProgress, progress))
	}
}

func (rs *RepoState) SetPublishFunc(fn func(ctx context.Context, comment string) (int64, error)) {
	rs.mu.Lock()
	rs.publishFn = fn
	rs.mu.Unlock()
}

// Failures the rename boundary knows how to report. They live here, not in
// pkg/commit, so this package does not have to depend on the implementation
// that produces them - the composition root translates. internal/gui reached
// for pkg/errmap the other way round and carried the dependency for twenty
// revisions before anybody noticed.
var (
	ErrRenameNameUnportable = errors.New("rename: the proposed name is not representable")
	ErrRenameTargetExists   = errors.New("rename: something already occupies the new name")
	ErrRenameBlockedInUse   = errors.New("rename: the system refused, the object is held open")
)

// SetRenameUnportableFunc wires the rename that clears a portable-name refusal.
//
// Read-write access is deliberately not required. The object is unversioned -
// the gate refused it before anything reached Subversion - so renaming it
// publishes nothing and asks the server for nothing. Demanding write access
// would leave a read-only member unable to tidy their own local folder.
func (rs *RepoState) SetRenameUnportableFunc(fn func(rel, newName string) error) {
	rs.mu.Lock()
	rs.renameUnportableFn = fn
	rs.mu.Unlock()
}

// RenameUnportable renames one refused object in this working copy.
func (rs *RepoState) RenameUnportable(rel, newName string) error {
	rs.mu.RLock()
	fn := rs.renameUnportableFn
	attached := rs.attached
	rs.mu.RUnlock()
	if !attached {
		return fmt.Errorf("rename not available for detached repo %s", rs.id)
	}
	if fn == nil {
		return fmt.Errorf("rename not available for repo %s", rs.id)
	}
	return fn(rel, newName)
}

// SetNoticeFuncs wires the local shout inbox for this working copy.
func (rs *RepoState) SetNoticeFuncs(listFn func() ([]contract.Notice, error), ackFn func(id string) error) {
	rs.mu.Lock()
	rs.noticeListFn = listFn
	rs.noticeAckFn = ackFn
	rs.mu.Unlock()
}

func (rs *RepoState) Publish(ctx context.Context, comment string) (int64, error) {
	rs.mu.RLock()
	fn := rs.publishFn
	access := rs.access
	attached := rs.attached
	rs.mu.RUnlock()
	if !attached {
		return 0, fmt.Errorf("publish not available for detached repo %s", rs.id)
	}
	if access != contract.AccessReadWrite {
		return 0, fmt.Errorf("REPO_READ_ONLY: repo %s is read-only", rs.id)
	}
	if fn == nil {
		return 0, fmt.Errorf("publish not available for repo %s", rs.id)
	}
	return fn(ctx, comment)
}

func (rs *RepoState) Notices() ([]contract.Notice, error) {
	rs.mu.RLock()
	fn := rs.noticeListFn
	rs.mu.RUnlock()
	if fn == nil {
		return nil, nil
	}
	return fn()
}

func (rs *RepoState) EmitEvent(evType string, payload any) {
	rs.mu.RLock()
	srv := rs.server
	id := rs.id
	rs.mu.RUnlock()
	if srv == nil {
		return
	}
	srv.Emit(srv.NewRepoEvent(id, evType, payload))
}

func (rs *RepoState) AckNotice(id string) error {
	rs.mu.RLock()
	fn := rs.noticeAckFn
	rs.mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(id)
}

// SetRecoveryStatsFunc wires a live reader of the commit service's
// crash-recovery counters into this RepoState; nil until called, in which
// case Snapshot reports the zero value.
func (rs *RepoState) SetRecoveryStatsFunc(fn func() contract.RecoveryStats) {
	rs.mu.Lock()
	rs.recoveryStatsFn = fn
	rs.mu.Unlock()
}

// SetWorkingCopySizeFunc wires the watcher's buffered manifest total into the
// status projection. The callback must not walk the filesystem.
func (rs *RepoState) SetWorkingCopySizeFunc(fn func() (int64, bool)) {
	rs.mu.Lock()
	rs.workingCopySizeFn = fn
	rs.mu.Unlock()
}

// SetLockFuncs wires the SVN lock and unlock operations into this RepoState.
// Both funcs receive absolute file paths; they handle WC-relative conversion internally.
func (rs *RepoState) SetLockFuncs(
	lockFn func(ctx context.Context, paths []string) (string, error),
	unlockFn func(ctx context.Context, paths []string) (string, error),
) {
	rs.mu.Lock()
	rs.lockFn = lockFn
	rs.unlockFn = unlockFn
	rs.mu.Unlock()
}

// ReservationSnapshot is what a wired listing function returns. It carries
// whatever freshness classification applies — fresh, a replayed remote stale
// artifact, an offline local mirror, or a total unknown (see
// pkg/reservation/v1.Result, the wire shape the remote serving-state worker
// answers with) — verbatim. RepoState and the IPC handler built on top of
// it never invent their own freshness judgement; they only relay one.
type ReservationSnapshot struct {
	Reservations []contract.Reservation
	Stale        bool
	// Offline means Reservations came from the desktop client's last local
	// mirror because the independent state SSH lane could not reach the
	// server. It is distinct from Stale, which is explicitly classified by
	// the remote serving-state worker itself.
	Offline bool
	// Detached means the server was reached and refused this client: it is no
	// longer one of its own, normally because someone deactivated it. Kept
	// apart from Offline because the two ask for opposite responses - wait for
	// the network, versus activate this client again - and reporting a
	// revocation as unreachability sends the reader to fix something that is
	// not broken.
	Detached bool
	// NotActive means the server's view lists the repository but not as
	// active - typically while its first publication still runs. The state
	// lane never asks about such a repository and no reservation can exist
	// for it, so it is no source at all rather than an unknown one: a single
	// new repository used to turn a server's lock tile into "0+?" for the
	// whole initial import (Windows Sandbox, 2026-09-24).
	NotActive bool
	// Unknown means the source has neither fresh data nor any prior
	// artifact to fall back to. Reservations must be empty; callers must
	// never treat Unknown as a confirmed zero.
	Unknown    bool
	AsOf       time.Time
	Generation string
}

// SetReservationFuncs wires the server-menu reservation inventory to this
// working copy.  The list callback may be present on read-only attachments;
// the release callback is deliberately nil there.
func (rs *RepoState) SetReservationFuncs(
	listFn func(ctx context.Context) (ReservationSnapshot, error),
	releaseFn func(ctx context.Context, path, expectedToken string, confirmRisk bool) error,
) {
	rs.mu.Lock()
	rs.reservationListFn = listFn
	rs.reservationReleaseFn = releaseFn
	rs.mu.Unlock()
}

// SetReservationListFunc replaces only the presentation source. The source
// remains valid for a projected repository without a local working copy;
// attaching and detaching a WC must not make a server-owned lock disappear.
func (rs *RepoState) SetReservationListFunc(fn func(ctx context.Context) (ReservationSnapshot, error)) {
	rs.mu.Lock()
	rs.reservationListFn = fn
	rs.mu.Unlock()
}

// SetReservationReleaseFunc replaces only the local mutation callback. It is
// cleared on detach while the server-owned listing callback remains wired.
func (rs *RepoState) SetReservationReleaseFunc(fn func(ctx context.Context, path, expectedToken string, confirmRisk bool) error) {
	rs.mu.Lock()
	rs.reservationReleaseFn = fn
	rs.mu.Unlock()
}

// ListReservations returns the last data known for this one attached
// working copy, exactly as its wired source classified it. An unwired or
// detached repo reports ReservationSnapshot{Unknown: true}, never a silent
// empty-but-confirmed list.
func (rs *RepoState) ListReservations(ctx context.Context) (ReservationSnapshot, error) {
	rs.mu.RLock()
	fn := rs.reservationListFn
	rs.mu.RUnlock()
	if fn == nil {
		return ReservationSnapshot{Unknown: true}, nil
	}
	return fn(ctx)
}

// ReleaseReservation performs the token-fenced release supplied by the daemon
// runtime.  It is distinct from the legacy repo.unlock picker path: callers
// can only target a row they just obtained from repo.reservation_list.
func (rs *RepoState) ReleaseReservation(ctx context.Context, path, expectedToken string, confirmRisk bool) error {
	rs.mu.RLock()
	fn := rs.reservationReleaseFn
	access := rs.access
	attached := rs.attached
	rs.mu.RUnlock()
	if !attached {
		return fmt.Errorf("reservation release not available for detached repo %s", rs.id)
	}
	if access != contract.AccessReadWrite {
		return fmt.Errorf("REPO_READ_ONLY: repo %s is read-only", rs.id)
	}
	if fn == nil {
		return fmt.Errorf("reservation release not available for repo %s", rs.id)
	}
	return fn(ctx, path, expectedToken, confirmRisk)
}

// Lock calls svn lock for the given absolute paths via the wired lockFn.
func (rs *RepoState) Lock(ctx context.Context, paths []string) (string, error) {
	rs.mu.RLock()
	fn := rs.lockFn
	access := rs.access
	rs.mu.RUnlock()
	if access != contract.AccessReadWrite {
		return "", fmt.Errorf("REPO_READ_ONLY: repo %s is read-only", rs.id)
	}
	if fn == nil {
		return "", fmt.Errorf("lock not available for repo %s", rs.id)
	}
	return fn(ctx, paths)
}

// Unlock calls svn unlock for the given absolute paths via the wired unlockFn.
func (rs *RepoState) Unlock(ctx context.Context, paths []string) (string, error) {
	rs.mu.RLock()
	fn := rs.unlockFn
	access := rs.access
	rs.mu.RUnlock()
	if access != contract.AccessReadWrite {
		return "", fmt.Errorf("REPO_READ_ONLY: repo %s is read-only", rs.id)
	}
	if fn == nil {
		return "", fmt.Errorf("unlock not available for repo %s", rs.id)
	}
	return fn(ctx, paths)
}

// Snapshot builds a contract.RepoStatus from live state and on-disk files.
// Reading head.rev and cache.json from disk keeps the IPC handler decoupled from
// the engine's internal structs while still serving fresh data.
func (rs *RepoState) Snapshot() contract.RepoStatus {
	rs.mu.RLock()
	state := rs.state
	passportIssues := append([]contract.PassportIssue(nil), rs.passportIssues...)
	state = passportOverlay(state, passportIssues)
	conn := rs.connectivity
	access := rs.access
	displayName := rs.displayName
	attached := rs.attached
	ownerRealmID := rs.ownerRealmID
	attachmentPolicy := rs.attachmentPolicy
	editingPolicy := rs.editingPolicy
	purpose := rs.purpose
	sparse := rs.sparse
	parentRepoID := rs.parentRepoID
	headRev := rs.headRev
	conflicts := rs.conflicts
	caseRenameSupported := rs.caseRenameFn != nil
	unportable := append([]contract.UnportableName(nil), rs.unportable...)
	lastSync := rs.lastSyncAt
	cycle := rs.cycle
	var publishProgress *contract.PublishProgress
	var reconcileProgress *contract.ReconcileProgress
	var workingCopyRecovery *contract.WorkingCopyRecoveryStatus
	if rs.workingCopyRecovery != nil {
		copy := *rs.workingCopyRecovery
		copy.Retained = append([]contract.WorkingCopyRetainedFile(nil), rs.workingCopyRecovery.Retained...)
		workingCopyRecovery = &copy
	}
	if rs.reconcileProgress != nil {
		copy := *rs.reconcileProgress
		reconcileProgress = &copy
	}
	if rs.publishProgress != nil {
		copied := *rs.publishProgress
		publishProgress = &copied
	}
	var currentOp *string
	if rs.currentOp != nil {
		value := *rs.currentOp
		currentOp = &value
	}
	wc := rs.localPath
	recoveryStatsFn := rs.recoveryStatsFn
	commitRecoveryRequiredFn := rs.commitRecoveryRequiredFn
	workingCopySizeFn := rs.workingCopySizeFn
	changeStormFn := rs.changeStormFn
	anchorBlocksFn := rs.anchorBlocksFn
	anchorDamageFn := rs.anchorDamageFn
	anchorRuntimeFn := rs.anchorRuntimeFn
	rs.mu.RUnlock()
	var anchorBlocks []contract.AnchorDownloadBlock
	if attached && anchorBlocksFn != nil {
		anchorBlocks = append(anchorBlocks, anchorBlocksFn()...)
	}
	var anchorDamage *contract.AnchorDamage
	if attached && anchorDamageFn != nil {
		anchorDamage = anchorDamageFn()
	}
	var anchorRuntime *contract.AnchorRuntimeStatus
	if attached && anchorRuntimeFn != nil {
		anchorRuntime = anchorRuntimeFn()
	}

	var recovery contract.RecoveryStats
	if recoveryStatsFn != nil {
		recovery = recoveryStatsFn()
	}
	commitRecoveryRequired := false
	if commitRecoveryRequiredFn != nil {
		commitRecoveryRequired = commitRecoveryRequiredFn()
	}
	workingCopyBytes, workingCopySizeKnown := int64(0), false
	var changeStorm *contract.ChangeStormStatus
	if attached && changeStormFn != nil {
		changeStorm = changeStormFn()
	}
	if workingCopySizeFn != nil {
		workingCopyBytes, workingCopySizeKnown = workingCopySizeFn()
	}

	localRev := int64(0)
	pending := contract.PendingStats{}
	if attached && wc != "" {
		localRev = readRevFile(filepath.Join(wc, ".filees", "state", "head.rev"))
		pending = readPendingStats(filepath.Join(wc, ".filees", "commit_cache", "cache.json"))
	}
	if headRev == 0 {
		headRev = localRev
	}
	// A release fence stops every ordinary writer. Project its current presence,
	// not a historical failure: successful recovery removes this overlay.
	state = fileReleaseState(state, attached, wc)

	snap := contract.RepoStatus{
		ChangeStorm:            changeStorm,
		WorkingCopyRecovery:    workingCopyRecovery,
		AnchorRuntime:          anchorRuntime,
		AnchorDownloadBlocks:   anchorBlocks,
		AnchorDamage:           anchorDamage,
		PassportIssues:         passportIssues,
		RepoID:                 rs.id,
		ServerID:               rs.serverID,
		DisplayName:            displayName,
		Attached:               attached,
		Access:                 access,
		OwnerRealmID:           ownerRealmID,
		AttachmentPolicy:       attachmentPolicy,
		EditingPolicy:          editingPolicy,
		State:                  state,
		Connectivity:           conn,
		LocalRevision:          localRev,
		HeadRevision:           headRev,
		WorkingCopyBytes:       workingCopyBytes,
		WorkingCopySizeKnown:   workingCopySizeKnown,
		Pending:                pending,
		Conflicts:              conflicts,
		CaseRenamePending:      attached && caseRenameSupported && commit.HasPendingCaseRename(wc),
		UnportableNames:        unportable,
		CurrentOperation:       currentOp,
		Cycle:                  cycle,
		PublishProgress:        publishProgress,
		ReconcileProgress:      reconcileProgress,
		Recovery:               recovery,
		CommitRecoveryRequired: commitRecoveryRequired,
		Purpose:                purpose,
		ParentRepoID:           parentRepoID,
		Sparse:                 sparse,
	}
	if rs.server != nil {
		snap.SyncPause.Paused, snap.SyncPause.Draining = rs.server.syncPause.RepoStatus(rs.id)
	}
	if !lastSync.IsZero() {
		snap.LastSyncAt = lastSync.UTC().Format(time.RFC3339)
	}
	if attached && wc != "" {
		var metadata struct {
			Revision int64  `json:"revision"`
			Date     string `json:"date"`
		}
		if raw, err := os.ReadFile(filepath.Join(wc, ".filees", "state", "last_commit.json")); err == nil && json.Unmarshal(raw, &metadata) == nil && metadata.Revision == localRev {
			if date, err := time.Parse(time.RFC3339Nano, metadata.Date); err == nil && !date.IsZero() {
				snap.LastCommitAt = date.UTC().Format(time.RFC3339Nano)
			}
		}
	}
	return snap
}

// Summary returns the minimal RepoSummary used in repo.list.
func (rs *RepoState) Summary() contract.RepoSummary {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return contract.RepoSummary{
		ID:               rs.id,
		ServerID:         rs.serverID,
		DisplayName:      rs.displayName,
		Attached:         rs.attached,
		Access:           rs.access,
		URL:              rs.url,
		LocalPath:        rs.localPath,
		State:            fileReleaseState(rs.state, rs.attached, rs.localPath),
		OwnerRealmID:     rs.ownerRealmID,
		AttachmentPolicy: rs.attachmentPolicy,
		ServerDeleted:    rs.serverDeleted, LocalCleanupPending: rs.localCleanupPending,
		LocalCopyPreserved: rs.localCopyPreserved,
		LocalCopyStatus:    rs.localCopyStatus,
		RetainUntil:        rs.retainUntil, RecoveryOperationID: rs.recoveryOperationID,
		RecoveryAvailable: rs.recoveryAvailable, RecoveryPending: rs.recoveryPending, CleanupError: rs.cleanupError,
		Purpose:              rs.purpose,
		ParentRepoID:         rs.parentRepoID,
		Sparse:               rs.sparse,
		LifecycleOperationID: rs.lifecycleOperationID, LifecycleError: rs.lifecycleError,
		CanRetryLifecycle: rs.canRetryLifecycle, CanAbandonLifecycle: rs.canAbandonLifecycle,
	}
}

func fileReleaseState(state string, attached bool, wc string) string {
	if attached && wc != "" && state == contract.StateActive && commit.HasPendingLocalMutation(wc) {
		return contract.StateDegraded
	}
	return state
}

// --- file-reading helpers (daemon reads its own state files) ---

// readRevFile reads the numeric revision from head.rev.
func readRevFile(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// cacheEntry mirrors the minimal shape of commit_cache/cache.json entries.
type cacheEntry struct {
	Abs   string `json:"abs"`
	IsDir bool   `json:"is_dir,omitempty"`
	Op    string `json:"op"`
}

// readPendingStats counts every operation the cache holds.
//
// It counted three of the five and summed bytes for four, so a working copy
// held on an unconfirmed rename reported an empty queue over a non-zero size.
// Whatever is added to opName must be added here too: an operation the cache
// can hold and this cannot count is a projection that disagrees with the
// daemon about whether there is work.
func readPendingStats(path string) contract.PendingStats {
	data, err := snapshotfile.ReadFile(path)
	if err != nil {
		return contract.PendingStats{}
	}
	var entries []cacheEntry
	if json.Unmarshal(data, &entries) != nil {
		var envelope struct {
			Schema  string       `json:"schema"`
			Entries []cacheEntry `json:"entries"`
		}
		if json.Unmarshal(data, &envelope) != nil || envelope.Schema != "filees.commit-cache/v2" {
			return contract.PendingStats{}
		}
		entries = envelope.Entries
	}
	var ps contract.PendingStats
	for _, e := range entries {
		switch e.Op {
		case "added":
			ps.Added++
		case "modified":
			ps.Modified++
		case "deleted":
			ps.Deleted++
		case "renamed":
			ps.Renamed++
		case "rename_uncertain":
			ps.RenameUncertain++
		}
		if e.Op != "deleted" && !e.IsDir && filepath.IsAbs(e.Abs) {
			if info, err := os.Stat(e.Abs); err == nil && info.Mode().IsRegular() {
				ps.TotalBytes += info.Size()
			}
		}
	}
	return ps
}

// readLastErrors reads the last n non-empty lines from errors.jsonl.
func readLastErrors(logPath string, n int) []string {
	f, err := os.Open(logPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var lines []string
	for sc.Scan() {
		if t := sc.Text(); t != "" {
			lines = append(lines, t)
		}
	}
	lines = errmap.ResolveRecoveryLines(lines)
	if len(lines) <= n {
		return lines
	}
	return lines[len(lines)-n:]
}
