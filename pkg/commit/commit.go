package commit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filees/internal/durable"
	"filees/internal/snapshotfile"
	"filees/pkg/activity"
	"filees/pkg/client"
	"filees/pkg/cloudfiles"
	contract "filees/pkg/contract/v1"
	"filees/pkg/errcat"
	"filees/pkg/errmap"
	"filees/pkg/filepolicy"
	"filees/pkg/runtime"
	"filees/pkg/shout"
	"filees/pkg/talk"
	"filees/pkg/watcher"
)

// DefaultConnectivityJournalDelay keeps self-healing transport blips out of
// the user-facing structured journal. Connectivity state and IPC events still
// change immediately, so tray and panel icons remain sensitive throughout.
const DefaultConnectivityJournalDelay = 45 * time.Second

// SizeTier mapuje górną granicę rozmiaru batcha na minimalny odstęp między commitami.
// Tiery powinny być posortowane rosnąco według MaxBytes.
// MaxBytes == 0 oznacza catch-all (pasuje do każdego rozmiaru).
type SizeTier struct {
	MaxBytes int64
	Interval time.Duration
}

// Rules configure commit behaviour.
type Rules struct {
	Window            time.Duration  // commit window (scanPeriod = window/2)
	MaxBatchFiles     int            // maximum physical files per commit; directories do not consume a slot
	MaxBatchBytes     int64          // target maximum payload; one oversized file is allowed alone
	BacklogFlushBytes int64          // force a batch when accumulated payload reaches this watermark
	ShutdownTimeout   time.Duration  // graceful final drain deadline
	ShoutPatterns     *regexp.Regexp // optional; if path matches => create ticket (rate limited)
	LockFirst         bool           // if true, try svn lock before commit
	NeedsLock         bool           // attach svn:needs-lock to newly added regular files
	RateLimitShout    time.Duration  // min duration between shouts
	NewLatency        time.Duration  // delay for new (Added) entries before commit (default 5m)
	ModifiedQuiet     time.Duration  // debounce: commit a Modified entry after this much quiet since its last write (default 2m)
	ModifiedMaxWait   time.Duration  // hard ceiling from a Modified entry's first unconfirmed write, never reset (default 5m)
	RenamedQuiet      time.Duration  // hold a rename/move in the local queue until this much quiet, so rename-then-move collapses into one move before SVN sees it (default 1m; ceiling ModifiedMaxWait)
	SizeTiers         []SizeTier     // size-adaptive intervals; empty = use Window only
	PollInterval      time.Duration  // HEAD polling interval; 0 = disabled
}

// effectiveInterval zwraca minimalny wymagany odstęp między commitami dla batcha o rozmiarze totalBytes.
// Zwraca 0 jeśli SizeTiers jest puste (brak ograniczeń).
func (r *Rules) effectiveInterval(totalBytes int64) time.Duration {
	for _, t := range r.SizeTiers {
		if t.MaxBytes <= 0 || totalBytes <= t.MaxBytes {
			return t.Interval
		}
	}
	if len(r.SizeTiers) > 0 {
		return r.SizeTiers[len(r.SizeTiers)-1].Interval
	}
	return 0
}

// Service wires events → staging → svn → tickets, respecting runtime gates.
type Service struct {
	// A scanner-owned per-folder storm fence. Does not stop observation,
	// passport renewal or recovery of an already attempted transaction.
	SyncHeld         func() bool
	OnQueueRestored  func(int)
	OnEventsAccepted func(int)
	stormUnaccepted  int // wcOpMu; includes events waiting for a successful cache save
	// Canonical recovery is provided by the attachment lifecycle, not SVN
	// writer retirement. Accept persists a decision before that lifecycle stops
	// the scanner/passports and reconstructs the WC. Both run under wcOpMu.
	PlanCanonicalRecovery   func(context.Context, string, int64) (*contract.CommitRecoveryPlan, error)
	AcceptCanonicalRecovery func(context.Context, string) error
	// CheckPublication admits only a new batch, after recovery and before WC
	// mutations. It never interrupts an already started durable transaction.
	CheckPublication func(context.Context) error
	// Pause fences ordinary sync cycles across every local working copy.
	// Configure before Run. Nil retains standalone/test operation.
	Pause *runtime.SyncPause
	// Admission covers publication and poll/update through their durable result.
	Admission *runtime.Admission
	Cli       client.Client
	Tickets   interface {
		CreateNotice(wc string, clientUUID, title, body string) (string, error)
	}
	Rules    Rules
	HostGate runtime.Gate
	RepoMtx  runtime.RepoMutex
	Logger   talk.Logger
	RepoURL  string
	// RealmID/OwnerRealmID drive the autolock priority check
	// (AUTOLOCK_CREATOR_OWNERSHIP_CONCEPT_V2.md): when they match, this
	// client's own realm is treated as this repo's owner and gets silent
	// lock priority instead of the manual edit-passport borrow flow.
	RealmID      string
	OwnerRealmID string
	UUID         string       // stable client UUID (persisted in .filees/state/client.uuid)
	ErrSink      *errmap.Sink // optional; structured error log (JSON Lines)
	// RequireSVNMetadata prevents daemon housekeeping from recreating an old
	// working-copy root after the user moves it elsewhere.
	RequireSVNMetadata bool
	Activity           interface {
		Record(activity.Entry) error
		Forget(repoID, path string) error
	}
	// OnConnectivity is called (async) when online/offline state changes.
	// Argument is "online" or "offline". May be nil.
	OnConnectivity func(string)
	// Status callbacks keep the public daemon snapshot current without exposing
	// commit internals to the IPC package.
	OnHeadRevision    func(int64)
	OnHeadObservation func(int64) // successful remote read, not a local display fallback
	SubscribeHeads    func() (<-chan HeadObservation, func())
	OnLastSync        func(time.Time)
	OnConflicts       func(int)
	// An update without new conflicts may still have skipped an old one.
	unresolvedConflicts atomic.Int64
	caseRenamePlan      *caseRenameDecision // wcOpMu; live consent is never persisted as a reusable plan
	OnUnportableNames   func([]UnportableName)
	OnCurrentOperation  func(*string)
	OnCycle             func(contract.CycleStatus)
	// OnPublishProgress reports the publication running now (nil when it
	// ends); see publish_progress.go.
	OnPublishProgress     func(*contract.PublishProgress)
	OnReconcileProgress   func(*contract.ReconcileProgress)
	OnWorkingCopyRecovery func(*contract.WorkingCopyRecoveryStatus)
	// OnPublicationHeld reports that publication has stopped on a local fault
	// (true) and that it has resumed (false). Without it a batch held forever
	// left the tray, the radar and the server indicator green while nothing
	// was being published - the owner's desktop, 2026-09-23.
	OnPublicationHeld func(bool)
	// heldMu guards the failure bookkeeping below; see publicationFailed.
	heldMu                   sync.Mutex
	heldConsecutive          int
	heldReported             bool
	heldLastJournaled        string
	publicationWaitJournaled map[errcat.Key]string // guarded by heldMu; never marks publication as failed
	// BeginPublish verifies edit-passport fencing and freezes lock mutation until
	// the returned release function is called after the publication attempt.
	BeginPublish func(context.Context, []string) (func(), error)
	// AutoUnlockOwned grants local RW on this repo's owned, currently
	// read-only paths right after a successful svn up, without acquiring
	// the real SVN lock yet (AUTOLOCK_CREATOR_OWNERSHIP_CONCEPT_V2.md §3).
	// With PerPathOwnership it also serves guest realms and removes speculative
	// RW when ownership is unknown; otherwise limited to repo owner. May be nil.
	AutoUnlockOwned  func(ctx context.Context, wc, realmID string) error
	PerPathOwnership bool
	// OnPathActivity resets close-grace after any further watcher activity.
	OnPathActivity func(string)
	// OnPathsPublished starts close-grace after a confirmed central commit.
	OnPathsPublished func([]string)
	// OnPathsRemoved forgets passports whose repository paths were deleted by a
	// confirmed commit (including rename sources).
	OnPathsRemoved func([]string)
	// OnBatchPublished is a notification after confirmed publication; recovery
	// may replay it. It is not a durable watcher checkpoint. Production wiring
	// uses the checked Capture/Acknowledge callbacks below: only observations
	// selected before mutation are persisted, never unrelated or later edits.
	RedetectFileModification func(string)
	OnLocalChangesReconciled func() // Local no-op queue retired, no server commit implied.
	OnBatchPublished         func()
	CapturePublication       func([]string) (*watcher.PublicationSnapshot, error)
	AcknowledgePublication   func(*watcher.PublicationSnapshot) error
	EventAcknowledged        func(watcher.Event) bool
	FenceFileRelease         func(context.Context, string, func() error) error
	FenceRecoveryPreserve    func(context.Context, []string, func() error) error
	FenceTreeMove            func(context.Context, string, string, func(*watcher.TreeMoveSnapshot) error) error
	RecoverTreeMove          func(context.Context, *watcher.TreeMoveSnapshot, func() error) error
	FenceFileDelete          func(context.Context, string, func(*watcher.FileDeleteSnapshot) error) error
	RecoverFileDelete        func(context.Context, *watcher.FileDeleteSnapshot, func() error) error
	// Emit, if non-nil, is called to publish IPC events (commit.completed, sync.completed, etc.).
	// The closure supplied by main.go wraps ipcserver.Server.Emit with the repo ID.
	Emit func(evType string, payload any)

	// internal
	repoID                   string // set from Run(); used by emit()
	wc                       string // set from Run(); local shout inbox / last_seen
	mu                       sync.Mutex
	unportableWake           chan struct{}
	wcOpMu                   sync.Mutex                                       // serialize publication, poll/update and event merging
	commitWriterBlocked      bool                                             // guarded by wcOpMu; an orphan native owner also requires recovery
	idlePollUntil            time.Time                                        // wcOpMu; one redundant automatic publication tick, never mutation proof
	workingRecoveryLastError string                                           // guarded by wcOpMu; journal only a changed cause
	workingRecoveryRequired  atomic.Bool                                      // also fences failed marker persistence
	recoveryRetry            recoveryRetryState                               // bounded local admission wakeup, not an operation queue
	commitRecoveryCached     atomic.Bool                                      // last CommitRecoveryRequired answer, for callers that must not wait on wcOpMu
	cacheSaveMu              sync.Mutex                                       // serialize cache snapshots and their durable replacement
	staging                  map[string]*stageItem                            // rel path -> info
	cachePath                string                                           // .filees/commit_cache/cache.json
	Anchor                   bool                                             // Explicit daemon lifecycle identity; never infer from a name/provider.
	AnchorMergeRevision      func() (int64, error)                            // Bound remote tree, not a guessed current HEAD.
	AnchorProjection         func(func(AnchorProjectionSnapshot) error) error // Holds the bound physical root through reconciliation.
	FenceReceivedDirectories func(context.Context, []string, func() error) error
	intentPlan               *intentPlanState         // guarded by wcOpMu; unaccepted plans die on restart
	commitRecoveryPlan       *commitRecoveryPlanState // guarded by wcOpMu; explicit retirement of a proven no-effect attempt
	intentReceipts           []intentReceipt          // guarded by mu; atomically stored with staging
	intentDiagnosticKey      string                   // guarded by wcOpMu; diagnostics only
	intentDiagnosticAt       time.Time
	receivedDeletes          map[string]bool // successful update removals, guarded by wcOpMu
	lastShout                time.Time
	ownershipUnknownAt       time.Time // first failed owned-access reconcile in a row; guarded by mu
	ownershipUnknownReported bool      // one journal warning per continuing unknown episode; guarded by mu
	lastCommit               time.Time // last successful commit (for size-adaptive interval)
	// One-shot shouting commit. Comment is consumed by the next tryCommitMode
	// that actually publishes; last_seen then jumps to that revision so this
	// installation does not badge its own shout.
	shoutComment    string
	shoutUsed       bool
	publishRevision int64

	// offline state — guarded by offMu (accessed from multiple goroutines)
	offMu                    sync.Mutex
	offline                  bool
	nextRetry                time.Time
	backoff                  time.Duration
	offlineJournalTimer      *time.Timer
	offlineJournalGeneration uint64
	offlineCause             string        // bounded latest cause, guarded by offMu
	connectivityJournalDelay time.Duration // tests may shorten; <=0 uses the default

	cacheResumed           atomic.Int64
	alreadyAccepted        atomic.Int64
	commitBatches          atomic.Int64
	recoveryDiagnosticKey  string // guarded by wcOpMu; not a recovery decision
	recoveryDiagnosticAt   time.Time
	recoveryJournalChecked string // transaction ID; guarded by wcOpMu; presentation only
}

// RecoveryStats is a point-in-time diagnostic snapshot; it is not an IPC type.
type RecoveryStats struct {
	CacheResumed    int64
	AlreadyAccepted int64
	CommitBatches   int64
}

func (s *Service) RecoveryStats() RecoveryStats {
	return RecoveryStats{
		CacheResumed:    s.cacheResumed.Load(),
		AlreadyAccepted: s.alreadyAccepted.Load(),
		CommitBatches:   s.commitBatches.Load(),
	}
}

type stageItem struct {
	ResolutionID            string // accepted interpretation of this still-pending item
	Rel                     string
	Abs                     string
	OldRel                  string // source path for Renamed; empty otherwise
	RenameVerified          bool
	MoveScheduled           bool
	IsDir                   bool
	Op                      watcher.OpType
	FirstSeen               time.Time // for Added latency; also the Modified debounce ceiling anchor
	LastSeen                time.Time // most recent write; anchors the Modified debounce quiet period
	ver                     uint64    // incremented on every in-place update
	placeholderWaitReported bool      // One diagnostic per pending foreign-provider episode; not durable.
}

type revisionCommitter interface {
	CommitWithRevision(ctx context.Context, rootDirectory, repoURL string, paths []string, message string, keepLocks bool) (string, int64, error)
}

func (s *Service) goOffline(cause error) {
	s.offMu.Lock()
	wasOnline := !s.offline
	if cause != nil {
		s.offlineCause = cause.Error()
		if len(s.offlineCause) > 8192 {
			s.offlineCause = s.offlineCause[:8192] + " [truncated]"
		}
	}
	s.offline = true
	s.backoff = nextBackoff(s.backoff)
	s.nextRetry = time.Now().Add(s.backoff)
	var journalGeneration uint64
	if wasOnline {
		s.offlineJournalGeneration++
		journalGeneration = s.offlineJournalGeneration
		if s.offlineJournalTimer != nil {
			s.offlineJournalTimer.Stop()
		}
		delay := s.connectivityJournalDelay
		if delay <= 0 {
			delay = DefaultConnectivityJournalDelay
		}
		s.offlineJournalTimer = time.AfterFunc(delay, func() {
			s.recordSustainedOffline(journalGeneration)
		})
	}
	s.offMu.Unlock()

	if wasOnline {
		s.Logger.Warnf("offline: network unreachable — queuing changes locally")
		if s.OnConnectivity != nil {
			go s.OnConnectivity("offline")
		}
		s.emit(contract.EvOfflineDetected, nil)
	}
}

func (s *Service) goOnline() {
	s.offMu.Lock()
	wasOffline := s.offline
	s.offline = false
	s.offlineCause = ""
	s.backoff = 0
	s.offlineJournalGeneration++
	if s.offlineJournalTimer != nil {
		s.offlineJournalTimer.Stop()
		s.offlineJournalTimer = nil
	}
	s.offMu.Unlock()

	if wasOffline {
		s.Logger.Infof("online: connection restored")
		if s.OnConnectivity != nil {
			go s.OnConnectivity("online")
		}
		s.emit(contract.EvOnlineRestored, nil)
	}
}

func (s *Service) recordSustainedOffline(generation uint64) {
	s.offMu.Lock()
	if !s.offline || generation != s.offlineJournalGeneration {
		s.offMu.Unlock()
		return
	}
	s.offlineJournalTimer = nil
	defer s.offMu.Unlock() // shutdown must wait for this final journal write

	s.ErrSink.Emit(errmap.Entry{
		Code:     errmap.CodeNetUnreachable,
		Key:      "net.unreachable",
		Severity: errmap.SevWarn,
		Hint:     errmap.HintRetryBackoff,
		Msg:      "Network unreachable — queuing changes locally",
		Details:  s.offlineCause,
	})
}

func (s *Service) cancelConnectivityJournal() {
	s.offMu.Lock()
	s.offlineJournalGeneration++
	if s.offlineJournalTimer != nil {
		s.offlineJournalTimer.Stop()
		s.offlineJournalTimer = nil
	}
	s.offMu.Unlock()
}

// emit publishes an IPC event if the Emit callback is wired.
func (s *Service) emit(evType string, payload any) {
	if s.Emit != nil {
		s.Emit(evType, payload)
	}
}

func (s *Service) setOperation(name string) func() {
	if s.OnCurrentOperation == nil {
		return func() {}
	}
	s.OnCurrentOperation(&name)
	return func() { s.OnCurrentOperation(nil) }
}

// isOfflineBackoff returns true when we're offline and still within the backoff window.
func (s *Service) isOfflineBackoff() bool {
	s.offMu.Lock()
	defer s.offMu.Unlock()
	return s.offline && time.Now().Before(s.nextRetry)
}

func nextBackoff(cur time.Duration) time.Duration {
	const max = 5 * time.Minute
	if cur <= 0 {
		return 5 * time.Second
	}
	if next := cur * 2; next < max {
		return next
	}
	return max
}

// restoreStartup holds admission through cache setup and durable recovery.
// Call before starting the periodic executors; helpers do not re-enter admission.
func (s *Service) restoreStartup(ctx context.Context, wc string) bool {
	release, err := s.Admission.EnterContext(ctx)
	if err != nil {
		return false
	}
	defer release()
	s.cachePath = filepath.Join(wc, ".filees", "commit_cache", "cache.json")
	cacheDir := filepath.Dir(s.cachePath)
	var cacheDirErr error
	if s.RequireSVNMetadata {
		_, cacheDirErr = os.Stat(cacheDir)
	} else {
		cacheDirErr = os.MkdirAll(cacheDir, 0o755)
	}
	if cacheDirErr != nil {
		s.Logger.Warnf("commit cache dir: %v — cache disabled", cacheDirErr)
		s.cachePath = ""
	} else {
		s.loadCache()
	}
	if _, err := s.recoverCommit(ctx, wc); err != nil {
		// recoverCommit journals the retained receipt and classified cause.
	}
	s.reconcileShouts(ctx, wc)
	return true
}

// BindWorkingCopy initializes identity before IPC callbacks become visible.
// A service belongs to one repository for its entire lifetime.
func (s *Service) BindWorkingCopy(repoID, wc string) {
	s.wcOpMu.Lock()
	defer s.wcOpMu.Unlock()
	if s.repoID != repoID || s.wc != wc {
		s.idlePollUntil = time.Time{}
	}
	if s.repoID != repoID {
		s.repoID = repoID
	}
	if s.wc != wc {
		s.wc = wc
	}
}

// SetDepth changes which part of a sparse working copy is present: rel ""
// or "." is the whole tree, anything else one path with its parents. It runs
// under the same operation lock as commits and polling updates, so choosing a
// path in the unattached browser never races the daemon's own svn on this
// working copy (implementation notes (not distributed) §1a).
func (s *Service) SetDepth(ctx context.Context, wc, rel, depth string) error {
	deepener, ok := s.Cli.(interface {
		UpdateSetDepth(context.Context, string, string, string) (string, error)
	})
	if !ok {
		return errors.New("SVN client cannot change working copy depth")
	}
	return s.WithWorkingCopyWrite(ctx, wc, func() error {
		_, err := deepener.UpdateSetDepth(ctx, wc, rel, depth)
		return err
	})
}

// AdoptPath takes one path into the working copy at a pinned revision,
// adopting the file already on disk (see client UpdateAdoptPath). It runs under
// the same working-copy lock as commits and updates, so an anchor never
// changes the copy underneath a publication.
func (s *Service) AdoptPath(ctx context.Context, wc, rel string, revision int64) error {
	if !safeIntentPath(rel) || revision <= 0 {
		return errors.New("invalid anchor adoption path or revision")
	}
	adopter, ok := s.Cli.(interface {
		UpdateAdoptPath(context.Context, string, string, int64) (string, error)
	})
	if !ok {
		return errors.New("SVN client cannot adopt a path into the working copy")
	}
	return s.WithWorkingCopyWrite(ctx, wc, func() error {
		// Recheck under the WC writer admission, not merely when a helper
		// reports a completed range. SVN must never trigger recursive recall.
		abs := filepath.Join(wc, filepath.FromSlash(rel))
		info, err := os.Lstat(abs)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || cloudfiles.NotOnDisk(abs) || cloudfiles.RecallsOnRead(info) {
			return errors.New("anchor adoption requires a fully resident regular file")
		}
		if s.Anchor {
			proof, err := ReadAnchorIntegrity(wc, rel)
			if err != nil || proof.Phase != "verified" || proof.URL != s.RepoURL || proof.Revision != revision {
				return AnchorIntegrityError(rel, errors.New("initial delivery has no verified receipt"))
			}
		}
		// Explicit download and the final FETCH_DATA can race to complete the
		// same adoption. Under this SAME writer guard, never update an already
		// tracked path back to the old receipt revision or touch local work.
		rows, err := s.Cli.Status(ctx, wc, []string{rel})
		if err != nil {
			return err
		}
		unversioned := false
		for _, row := range rows {
			name := row.Path
			if filepath.IsAbs(name) {
				name, _ = filepath.Rel(wc, name)
			}
			if filepath.ToSlash(name) != rel {
				continue
			}
			switch row.Item {
			case "unversioned":
				unversioned = true
			case "normal", "modified", "replaced", "conflicted":
				return nil // tracked, preserve its BASE, properties and edits
			case "added", "deleted", "missing", "obstructed", "incomplete":
				return errors.New("anchor adoption cannot replace scheduled or obstructed local work")
			}
		}
		if !unversioned {
			return errors.New("anchor adoption requires an unversioned file or a confirmed tracked path")
		}
		_, err = adopter.UpdateAdoptPath(ctx, wc, rel, revision)
		return err
	})
}

// Run consumes watcher events and periodically performs commits.
func (s *Service) Run(ctx context.Context, repoID, wc string, events <-chan watcher.Event) {
	defer s.cancelConnectivityJournal()
	s.BindWorkingCopy(repoID, wc)
	if !s.workingCopyAvailable(wc) {
		s.Logger.Warnf("working copy metadata disappeared at %s", wc)
		return
	}
	lg := s.Logger
	if s.Rules.NewLatency <= 0 {
		s.Rules.NewLatency = 5 * time.Minute
	}
	if s.Rules.ModifiedQuiet <= 0 {
		s.Rules.ModifiedQuiet = 2 * time.Minute
	}
	if s.Rules.ModifiedMaxWait <= 0 {
		s.Rules.ModifiedMaxWait = 5 * time.Minute
	}
	if s.Rules.RenamedQuiet <= 0 {
		s.Rules.RenamedQuiet = time.Minute
	}
	if s.Rules.MaxBatchFiles <= 0 {
		s.Rules.MaxBatchFiles = 1000
	}
	if s.Rules.MaxBatchBytes <= 0 {
		s.Rules.MaxBatchBytes = 512 * 1024 * 1024
	}
	if s.Rules.BacklogFlushBytes <= 0 {
		s.Rules.BacklogFlushBytes = 1024 * 1024 * 1024
	}
	if s.Rules.ShutdownTimeout <= 0 {
		s.Rules.ShutdownTimeout = 10 * time.Minute
	}
	st := make(map[string]*stageItem)
	s.staging = st

	if !s.restoreStartup(ctx, wc) {
		// The watcher is already running. Even an aborted startup must drain
		// its final scan; otherwise it can block forever or lose queued changes.
		s.cachePath = filepath.Join(wc, ".filees", "commit_cache", "cache.json")
		if _, err := os.Stat(filepath.Dir(s.cachePath)); err == nil {
			s.loadCache()
		} else {
			s.cachePath = ""
			runtime.FinalizationError(ctx, err)
		}
		for ev := range events {
			s.acceptEvent(ev)
		}
		runtime.FinalizationError(ctx, s.saveCacheChecked())
		return
	}

	window := s.Rules.Window
	if s.OnQueueRestored != nil {
		s.OnQueueRestored(len(s.staging))
	}
	if window <= 0 {
		window = 30 * time.Second
	}
	ticker := time.NewTicker(window)
	defer ticker.Stop()
	cycleID := uint64(0)
	lastTick := time.Time{}
	projectCycle := func(phase string, next time.Time) {
		if s.OnCycle == nil {
			return
		}
		status := contract.CycleStatus{ID: cycleID, Phase: phase}
		if !lastTick.IsZero() {
			status.LastTickAt = lastTick.UTC().Format(time.RFC3339Nano)
		}
		if !next.IsZero() {
			status.NextTickAt = next.UTC().Format(time.RFC3339Nano)
		}
		s.OnCycle(status)
	}
	projectCycle(contract.CycleWaiting, time.Now().Add(window))
	defer projectCycle(contract.CycleStopped, time.Time{})

	if s.Rules.PollInterval > 0 {
		runtime.Go(ctx, func() { s.runPoller(ctx, wc) })
	}
	s.unportableWake = make(chan struct{}, 1)
	runtime.Go(ctx, func() { s.runUnportableSweep(ctx, wc) })

	// A confirmed limited batch owns one coalesced continuation, not a new
	// timer period. Return to this select between publications so events and
	// cancellation can run; reacquire all publication gates for each batch.
	continueBatch := make(chan struct{}, 1)
	continuationReady := false
	runBatch := func(at time.Time, what string) {
		if s.Pause.Paused(s.repoID) {
			return
		} // retain a confirmed batch's continuation through a pause
		followup := continuationReady
		continuationReady = false
		select {
		case <-continueBatch:
		default:
		}
		cycleID++
		lastTick = at
		projectCycle(contract.CycleRunning, time.Time{})
		more := false
		if s.isOfflineBackoff() {
			lg.Debugf("offline: skipping commit attempt (backoff active)")
			s.saveCache()
		} else {
			var err error
			more, err = s.tryAutomaticBatch(ctx, wc, followup)
			skipped := errors.Is(err, errIdlePublicationTick)
			if skipped {
				err = nil // No publication attempt: do not clear an existing failure.
			}
			pausedAttempt := errors.Is(err, runtime.ErrSyncPaused)
			if pausedAttempt {
				// Pause can race the pre-check while admission is waiting. Keep
				// the confirmed tail without logging or clearing a real HOLD.
				continuationReady, err = followup, nil
			}
			if saveErr := s.saveCacheChecked(); saveErr != nil {
				err = errors.Join(err, fmt.Errorf("persist automatic batch queue: %w", saveErr))
			}
			if err != nil {
				more = false
				s.recordCommitFailureContext(ctx, what, err)
			} else if !pausedAttempt && !skipped {
				s.publicationSucceeded()
			}
		}
		next := time.Now().Add(window)
		if more {
			lg.Infof("commit batch confirmed; continuing immediately with %d pending entries", s.stagingLen())
			continuationReady = true
			continueBatch <- struct{}{}
			next = time.Now()
		}
		projectCycle(contract.CycleWaiting, next)
	}
	finish := func() {
		if !s.workingCopyAvailable(wc) {
			lg.Infof("commit service stop: working copy moved")
			return
		}
		if runtime.MemoryStopping(ctx) {
			runtime.FinalizationError(ctx, s.saveCacheChecked())
		} else {
			s.shutdownDrain(wc)
		}
		lg.Infof("commit service stop")
	}
	acceptQueued := func() (closed, full bool) {
		batch, closed := queuedBatchEvents(events)
		if len(batch) > 0 {
			// These events have left the channel: preserve them even when
			// cancellation raced this select, as in the shutdown drain.
			s.acceptEvents(context.Background(), batch)
		}
		if closed {
			finish()
		}
		return closed, len(batch) == 64
	}

	pauseChanged := s.Pause.Changes()
	wasPaused := s.Pause.Paused(s.repoID)
	for {
		select {
		case <-pauseChanged:
			pauseChanged = s.Pause.Changes()
			paused := s.Pause.Paused(s.repoID)
			if !paused && (wasPaused || continuationReady) {
				if closed, full := acceptQueued(); closed {
					return
				} else if full {
					select {
					case continueBatch <- struct{}{}:
					default:
					}
				} else {
					runBatch(time.Now(), "resumed commit failed")
				}
			}
			wasPaused = paused
		case <-ctx.Done():
			if !s.workingCopyAvailable(wc) {
				lg.Infof("commit service stop: working copy moved")
				return
			}
			// The watcher closes its channel after its final state save. Consume
			// everything it emitted before beginning the bounded shutdown drain.
			for ev := range events {
				s.acceptEvent(ev)
			}
			finish()
			return
		case ev, ok := <-events:
			if !ok {
				finish()
				return
			}
			if !s.workingCopyAvailable(wc) {
				lg.Infof("commit service stop: working copy moved")
				return
			}
			batch := []watcher.Event{ev}
		drainEvents:
			for len(batch) < 64 {
				select {
				case next, open := <-events:
					if !open {
						break drainEvents
					}
					batch = append(batch, next)
				default:
					break drainEvents
				}
			}
			s.acceptEvents(ctx, batch)
			if continuationReady && len(batch) == 64 {
				continue // Ingest an event backlog before selecting the next batch.
			}
			stagedBytes, watermarkEligible := s.watermarkState(time.Now())
			if stagedBytes >= s.Rules.BacklogFlushBytes && watermarkEligible && !s.isOfflineBackoff() {
				// A high watermark may accelerate stable modifications, but it must
				// never bypass NewLatency for a newly-created file. Large files can
				// cross the watermark while they are still being written or just
				// before an application atomically renames its temporary path.
				runBatch(time.Now(), "high-water commit failed")
			}
		case <-continueBatch:
			if !s.workingCopyAvailable(wc) {
				lg.Infof("commit service stop: working copy moved")
				return
			}
			closed, full := acceptQueued()
			if closed {
				return
			}
			if full {
				continueBatch <- struct{}{}
				continue
			}
			runBatch(time.Now(), "continuation commit failed")
		case tickAt := <-ticker.C:
			if !s.workingCopyAvailable(wc) {
				lg.Infof("commit service stop: working copy moved")
				return
			}
			// A buffered tick may win the select over our continuation token.
			// It must observe the same queued edits before publishing the tail.
			if continuationReady {
				closed, full := acceptQueued()
				if closed {
					return
				}
				if full {
					continue
				}
			}
			runBatch(tickAt, "commit attempt failed")
		}
	}
}

func (s *Service) acceptEvent(ev watcher.Event) {
	s.acceptEvents(context.Background(), []watcher.Event{ev})
}

// recordCommitFailure writes the classified fault to errors.jsonl and the
// talk log. tryCommit used to Warnf only, which never reached `filees log`.
func (s *Service) recordCommitFailure(what string, err error) {
	var waiting errcat.Fault
	if errors.As(err, &waiting) && isPublicationWaiting(waiting.Key) {
		if other := withoutPublicationWaiting(err); other != nil {
			err = other // A joined persistence failure must not become an INFO.
		} else {
			s.heldMu.Lock()
			if s.publicationWaitJournaled == nil {
				s.publicationWaitJournaled = make(map[errcat.Key]string)
			}
			fresh := s.publicationWaitJournaled[waiting.Key] != waiting.Error()
			s.publicationWaitJournaled[waiting.Key] = waiting.Error()
			s.heldMu.Unlock()
			if fresh {
				s.ErrSink.Emit(errmap.Classify(err))
				s.Logger.Infof("publication waiting: %v", err)
			}
			return // Retain queue and any independently established HOLD.
		}
	}
	if IsLocalMutationPending(err) {
		return // Local release recovery is not a failed publication.
	}
	var held *recoveryFailure
	if errors.As(err, &held) {
		return // Already journaled by recovery or explicit-intent HOLD reporting.
	}
	entry := errmap.Classify(err)
	// Network faults are journaled once by the sustained-offline timer. The
	// immediate failure path still logs technically and updates connectivity,
	// but must not bypass the 45-second UX grace window.
	if !entry.IsNetwork() && s.publicationFailed(string(entry.Code)+"\x00"+err.Error()) {
		ts := time.Now()
		s.ErrSink.EmitAt(ts, entry)
		var collision errcat.Fault
		if entry.Key == "sync.case_collision" && errors.As(err, &collision) {
			s.recordActivity(collision.Details["path"], watcher.Deleted, activity.Failed, 0,
				ts.UTC().Format(time.RFC3339)+":"+string(entry.Code))
		}
	}
	s.Logger.Warnf("%s [%s]: %v", what, entry.Code, err)
}

func isPublicationWaiting(key errcat.Key) bool {
	return key == "sync.download_integrity_pending" || key == errcat.KeyAnchorTreeWaiting
}

// Keep independent joined failures visible, especially queue persistence.
func withoutPublicationWaiting(err error) error {
	if err == nil {
		return nil
	}
	if fault, ok := err.(errcat.Fault); ok {
		if isPublicationWaiting(fault.Key) {
			return nil
		}
		return err
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var remaining []error
		for _, child := range joined.Unwrap() {
			if other := withoutPublicationWaiting(child); other != nil {
				remaining = append(remaining, other)
			}
		}
		return errors.Join(remaining...)
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		if child := wrapped.Unwrap(); child != nil {
			return withoutPublicationWaiting(child)
		}
	}
	return err
}

// heldAfter is how many consecutive failed cycles it takes to call publication
// held. One failed cycle is often a moment's contention - a working copy
// briefly locked by an update - and should not turn the tray red; the second
// cycle, 30 s later, is no longer a moment.
const heldAfter = 2

// publicationFailed counts a non-network failure and reports whether it should
// be journaled: once per distinct failure, not once per 30-second retry. The
// same held batch used to write the same entry every cycle, forever.
func (s *Service) publicationFailed(key string) bool {
	s.heldMu.Lock()
	s.heldConsecutive++
	report := s.heldConsecutive >= heldAfter && !s.heldReported
	if report {
		s.heldReported = true
	}
	journal := key != s.heldLastJournaled
	s.heldLastJournaled = key
	s.heldMu.Unlock()
	if report && s.OnPublicationHeld != nil {
		s.OnPublicationHeld(true)
	}
	return journal
}

// publicationSucceeded ends a held episode: the next failure, even an
// identical one, is new again and is journaled.
func (s *Service) publicationSucceeded() {
	s.heldMu.Lock()
	wasHeld := s.heldReported
	s.heldConsecutive, s.heldReported, s.heldLastJournaled = 0, false, ""
	s.publicationWaitJournaled = nil
	s.heldMu.Unlock()
	if wasHeld && s.OnPublicationHeld != nil {
		s.OnPublicationHeld(false)
	}
}

func (s *Service) recordActivity(rel string, op watcher.OpType, stage activity.Stage, revision int64, errorID string) {
	if s.Activity == nil || s.repoID == "" || rel == "" {
		return
	}
	kind := activity.Modified
	switch op {
	case watcher.Added:
		kind = activity.Added
	case watcher.Deleted:
		kind = activity.Deleted
	case watcher.Renamed:
		kind = activity.Renamed
	}
	var size *int64
	if op != watcher.Deleted && s.wc != "" {
		if info, err := os.Stat(filepath.Join(s.wc, filepath.FromSlash(rel))); err == nil && info.Mode().IsRegular() {
			value := info.Size()
			size = &value
		}
	}
	cloudReconcile := false
	if s.Anchor && s.wc != "" && (stage == activity.Detected || stage == activity.Pending) && (op == watcher.Added || op == watcher.Modified) {
		abs := filepath.Join(s.wc, filepath.FromSlash(rel))
		if cloudfiles.IsPlaceholder(abs) {
			local, _ := cloudfiles.LocalState(abs)
			cloudReconcile = !local
		}
	}
	if err := s.Activity.Record(activity.Entry{RepoID: s.repoID, Path: filepath.ToSlash(rel), Kind: kind, Stage: stage, Revision: revision, ErrorID: errorID, Size: size, CloudReconciling: cloudReconcile}); err != nil {
		s.Logger.Warnf("activity journal: %v", err)
		return
	}
	s.emit(contract.EvActivityChanged, nil)
}

// forgetActivity clears any journal entry for rel. Used when a staged
// operation is cancelled before it ever reached the repository, so there is
// nothing left that will advance a stale Pending entry.
func (s *Service) forgetActivity(rel string) {
	if s.Activity == nil || s.repoID == "" || rel == "" {
		return
	}
	if err := s.Activity.Forget(s.repoID, filepath.ToSlash(rel)); err != nil {
		s.Logger.Warnf("activity journal: forget %s: %v", rel, err)
		return
	}
	s.emit(contract.EvActivityChanged, nil)
}

func (s *Service) shutdownDrain(wc string) {
	if !s.workingCopyAvailable(wc) {
		return
	}
	s.saveCache()
	if s.SyncHeld != nil && s.SyncHeld() {
		return
	}
	if HasPendingLocalMutation(wc) {
		return // Preserve queued edits; recovery alone may clear the fence.
	}
	drainCtx, cancel := context.WithTimeout(context.Background(), s.Rules.ShutdownTimeout)
	s.drain(drainCtx, wc)
	cancel()
	s.saveCache()
}

// HeadObservation is short-lived and bound to its originating attachment.
// A legacy slot permits a live read, never replay of a cached revision.
type HeadObservation struct {
	Revision   int64
	UUID       string
	Current    func() bool
	LegacySlot func(context.Context) (func(), bool)
}

func (s *Service) runPoller(ctx context.Context, wc string) {
	headRevPath := filepath.Join(wc, ".filees", "state", "head.rev")
	if !s.workingCopyAvailable(wc) {
		return
	}
	// Establish the revision baseline immediately. Without this, a fresh WC
	// that is already at HEAD reports revision 0 through IPC until the first
	// poll interval elapses (and historically never wrote head.rev at all).
	pauseChanged := s.Pause.Changes()
	wasPaused := s.Pause.Paused(s.repoID)
	var heads <-chan HeadObservation
	var unsubscribe func()
	setSubscription := func(paused bool) {
		if unsubscribe != nil {
			unsubscribe()
			unsubscribe = nil
			heads = nil
		}
		if !paused && s.SubscribeHeads != nil {
			heads, unsubscribe = s.SubscribeHeads()
		}
	}
	setSubscription(wasPaused)
	defer func() {
		if unsubscribe != nil {
			unsubscribe()
		}
	}()
	// Waiting for a batch must not stop recovery of a local interrupted operation.
	localTick := func() {
		if s.SubscribeHeads == nil {
			s.pollOnce(ctx, wc, headRevPath)
		} else {
			s.pollObserved(ctx, wc, headRevPath, &HeadObservation{})
		}
	}
	localTick()
	var lastRound time.Time
	ticker := time.NewTicker(s.Rules.PollInterval)
	defer ticker.Stop()
	for {
		retry, retryChanged := s.recoveryRetry.snapshot()
		select {
		case <-ctx.Done():
			return
		case observation := <-heads:
			if !s.workingCopyAvailable(wc) {
				return
			}
			if s.isOfflineBackoff() || s.Pause.Paused(s.repoID) || !observation.Current() {
				continue
			}
			if observation.LegacySlot != nil && !s.readLegacyHead(ctx, &observation) {
				continue
			}
			s.pollObserved(ctx, wc, headRevPath, &observation)
			lastRound = time.Now()
		case <-retryChanged:
			// Another existing worker deferred recovery while this poller slept.
			continue
		case <-retry:
			if s.recoveryRetry.consume(retry) && s.workingCopyAvailable(wc) &&
				!s.Pause.Paused(s.repoID) && !s.isOfflineBackoff() &&
				(s.workingRecoveryRequired.Load() || HasPendingWorkingCopyRecovery(wc)) {
				localTick()
			}
		case <-pauseChanged:
			pauseChanged = s.Pause.Changes()
			paused := s.Pause.Paused(s.repoID)
			if paused != wasPaused {
				setSubscription(paused)
			}
			if wasPaused && !paused && s.workingCopyAvailable(wc) && !s.isOfflineBackoff() {
				localTick()
			}
			wasPaused = paused
		case <-ticker.C:
			if !s.workingCopyAvailable(wc) {
				return
			}
			if s.isOfflineBackoff() {
				s.Logger.Debugf("poll: offline — skipping")
				continue
			}
			if heads == nil || time.Since(lastRound) >= 2*s.Rules.PollInterval {
				localTick()
			}
		}
	}
}

// pollOnce checks HEAD revision against local and runs svn update when behind.
func (s *Service) pollOnce(ctx context.Context, wc, headRevPath string) {
	s.pollObserved(ctx, wc, headRevPath, nil)
}

// Queue outside the WC mutex. A large recovery or pull must never keep one
// of the old server's two observation slots occupied.
func (s *Service) readLegacyHead(ctx context.Context, o *HeadObservation) bool {
	done, ok := o.LegacySlot(ctx)
	if !ok {
		return false
	}
	defer done()
	ctx, leave, err := s.Pause.EnterPull(ctx, s.repoID)
	if err != nil {
		return false
	}
	defer leave()
	release, err := s.Admission.EnterContext(ctx)
	if err != nil {
		return false
	}
	defer release()
	if !o.Current() {
		return false
	}
	rev, err := s.Cli.Revision(ctx, s.RepoURL)
	if err != nil {
		if ctx.Err() == nil && o.Current() {
			if client.IsNetworkError(err) {
				s.goOffline(fmt.Errorf("poll HEAD revision: %w", err))
			} else {
				s.Logger.Warnf("poll: HEAD revision: %v", err)
			}
		}
		return false
	}
	o.Revision = rev
	return o.Current()
}
func (s *Service) pollObserved(ctx context.Context, wc, headRevPath string, observation *HeadObservation) {
	ctx, leave, pauseErr := s.Pause.EnterPull(ctx, s.repoID)
	if pauseErr != nil {
		return
	}
	defer leave()
	release, err := s.Admission.EnterContext(ctx)
	if err != nil {
		return
	}
	defer release()
	s.wcOpMu.Lock()
	defer s.wcOpMu.Unlock()
	s.idlePollUntil = time.Time{}
	if HasPendingCaseRename(wc) {
		return // Only the exact confirmed decision may advance this WC.
	}
	if s.workingRecoveryRequired.Load() || HasPendingWorkingCopyRecovery(wc) {
		out, recoveryErr := s.recoverWorkingCopy(ctx, wc)
		if recoveryErr != nil {
			if ctx.Err() == nil && !IsWorkingCopyRecoveryWaiting(recoveryErr) && s.workingRecoveryLastError != recoveryErr.Error() {
				s.workingRecoveryLastError = recoveryErr.Error()
				s.Logger.Warnf("local SVN recovery remains pending: %v", recoveryErr)
				s.ErrSink.Emit(errmap.Classify(recoveryErr))
			}
			return
		}
		s.workingRecoveryLastError = ""
		s.RecordUpdate(ctx, s.repoID, wc, out)
	}
	// Only an already acquired, current server observation may share the
	// native writer inspection. Equality avoids a second local process,
	// never a check before update; no receipt survives this poll.
	equalAt := time.Time{}
	inspect := s.requireIdleCommitWriter
	if reader, ok := s.Cli.(interface {
		InspectWriterAtHead(context.Context, string, string, string, int64) (string, bool, error)
	}); ok && observation != nil && observation.Current != nil && observation.Current() &&
		(observation.LegacySlot != nil || observation.UUID != "") && s.stagingLen() == 0 {
		inspect = func(ctx context.Context, wc string) error {
			started := time.Now() // include admission and any sibling WC observations in the freshness bound
			id, equal, err := reader.InspectWriterAtHead(ctx, wc, s.RepoURL, observation.UUID, observation.Revision)
			if equal && id == "" && err == nil {
				equalAt = started
			}
			return s.checkCommitWriter(id, err)
		}
	}
	if _, err := s.recoverCommitChecked(ctx, wc, inspect); err != nil {
		// Recovery journals HOLD once per cause, with periodic reminders.
		return
	}
	if s.SyncHeld != nil && s.SyncHeld() {
		return
	}
	// A watcher also observes files materialized by update. Reconcile locally
	// even at unchanged HEAD/offline, without waiting for the publish debounce.
	s.reconcileCleanPending(ctx, wc)
	var headRev, localRev int64
	if !equalAt.IsZero() && time.Since(equalAt) < time.Second && observation.Current() {
		headRev, localRev = observation.Revision, observation.Revision
		if observation.LegacySlot != nil && s.OnHeadObservation != nil {
			s.OnHeadObservation(headRev)
		}
	} else if observation != nil && observation.LegacySlot == nil {
		if observation.Current == nil || !observation.Current() || observation.UUID == "" {
			return
		}
		reader, ok := s.Cli.(interface {
			BoundWorkingRevision(context.Context, string, string, string) (int64, error)
		})
		if !ok {
			return
		}
		localRev, err = reader.BoundWorkingRevision(ctx, wc, s.RepoURL, observation.UUID)
		if err != nil {
			s.Logger.Warnf("poll: local HEAD identity: %v", err)
			return
		}
		if !observation.Current() {
			return
		}
		headRev = observation.Revision
	} else {
		if observation != nil {
			if !observation.Current() {
				return
			}
			headRev = observation.Revision
		} else {
			headRev, err = s.Cli.Revision(ctx, s.RepoURL)
		}
		if err != nil {
			if client.IsNetworkError(err) {
				s.goOffline(fmt.Errorf("poll HEAD revision: %w", err))
			} else {
				s.Logger.Warnf("poll: HEAD revision: %v", err)
			}
			return
		}

		// The direct URL read itself was authoritative, even when the
		// independent local baseline cannot be inspected.
		if (observation == nil || observation.Current()) && s.OnHeadObservation != nil {
			s.OnHeadObservation(headRev)
		}
		localRev, err = s.Cli.Revision(ctx, wc)
		if err != nil {
			s.Logger.Warnf("poll: local revision: %v", err)
			return
		}
	}
	if observation != nil && observation.LegacySlot == nil && headRev < localRev {
		s.Logger.Warnf("poll: observed HEAD precedes the working revision")
		return
	}
	if observation != nil && !observation.Current() {
		return
	}
	if observation != nil && observation.LegacySlot == nil && s.OnHeadObservation != nil {
		s.OnHeadObservation(headRev)
	}
	s.goOnline()

	if headRev <= localRev {
		// Lock release does not create a repository revision. Restore the
		// owner's local RW after quiet-grace even when content is unchanged.
		s.ReconcileOwnedAccess(ctx, wc)
		if err := s.writeStateString(headRevPath, fmt.Sprintf("%d\n", localRev)); err != nil {
			s.Logger.Warnf("poll: persist local revision: %v", err)
		} else if headRev == localRev && wc == s.wc && ctx.Err() == nil {
			s.idlePollUntil = time.Now().Add(time.Minute)
		}
		if s.OnHeadRevision != nil {
			s.OnHeadRevision(localRev)
		}
		return // already up to date
	}

	status, err := s.Cli.Status(ctx, wc, nil)
	if err != nil {
		s.Logger.Warnf("poll: svn status before update failed: %v — update deferred", err)
		return
	}
	blocked, err := s.blocksIncomingUpdate(ctx, wc, status)
	if err != nil {
		s.Logger.Warnf("poll: checking previously moved file: %v", err)
		return
	}
	if blocked {
		s.Logger.Infof("poll: update deferred while working copy contains local removals")
		return
	}

	s.Logger.Infof("poll: HEAD r%d > local r%d — running svn update", headRev, localRev)
	if observation != nil && !observation.Current() {
		return
	}
	if err := CheckAnchorIntegrity(wc, []string{"."}); err != nil {
		s.Logger.Warnf("poll update held: %v", err)
		return // Preserve the initial-delivery evidence and every local edit.
	}
	if s.SyncHeld != nil && s.SyncHeld() {
		return
	}
	done := s.setOperation("sync")
	defer done()
	var out string
	if s.Anchor {
		out, err = s.recoverWorkingCopy(ctx, wc)
	} else {
		out, err = s.Cli.Update(ctx, wc)
	}
	if err != nil {
		if errors.Is(err, client.ErrPullPaused) {
			if persistErr := s.setWorkingCopyRecovery(wc, "waiting", nil); persistErr != nil {
				s.ErrSink.Emit(errmap.Classify(persistErr))
			}
			return
		}
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return // Our shutdown is deferred work, not a synchronization fault.
		}
		if client.IsNetworkError(err) {
			s.goOffline(fmt.Errorf("poll update: %w", err))
			return
		}
		// A lock left by an interrupted update is ours to clear, not a fault
		// to keep reporting forever. pkg/clientview.Sync already applies
		// this exact cleanup-then-retry-once for the service working copy
		// (2026-09-03: a locked WC there failed every sync silently,
		// misread as "server not responding" though the server was never
		// contacted). Ordinary attached repos never got the same fix and
		// hit the identical failure live, 2026-09-26: once locked, every
		// following poll re-failed identically with no recovery short of a
		// manual `svn cleanup` nobody using this product would think to run.
		if !s.Anchor && errmap.Classify(err).Key == errcat.KeyWorkingCopyBusy {
			if _, cleanErr := s.Cli.Cleanup(ctx, wc); cleanErr == nil {
				out, err = s.Cli.Update(ctx, wc)
			}
		}
		if err != nil {
			if errors.Is(err, client.ErrPullPaused) {
				if persistErr := s.setWorkingCopyRecovery(wc, "waiting", nil); persistErr != nil {
					s.ErrSink.Emit(errmap.Classify(persistErr))
				}
				return
			}
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return
			}
			s.Logger.Warnf("poll: svn update failed: %v\n%s", err, out)
			s.ErrSink.Emit(errmap.Classify(err))
			return
		}
	}

	s.ReconcileUpdateConflicts(ctx, wc, out)

	s.ReconcileOwnedAccess(ctx, wc)

	s.Logger.Infof("poll: updated to r%d", headRev)
	s.RecordUpdate(ctx, s.repoID, wc, out)
	s.reconcileShouts(ctx, wc)
	_ = s.writeStateString(headRevPath, fmt.Sprintf("%d\n", headRev))
	if s.OnHeadRevision != nil {
		s.OnHeadRevision(headRev)
	}
	if s.OnLastSync != nil {
		s.OnLastSync(time.Now())
	}
	s.emit(contract.EvSyncCompleted, contract.SyncCompletedPayload{Revision: headRev})
}

func (s *Service) addEvent(ev watcher.Event) {
	s.wcOpMu.Lock()
	defer s.wcOpMu.Unlock()
	s.addEventLocked(ev)
}

func (s *Service) addEventLocked(ev watcher.Event) {
	if s.OnPathActivity != nil {
		s.OnPathActivity(ev.Path)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// normalize key = rel posix path
	key := ev.Rel
	if s.nativeMover() != nil && ev.Op == watcher.Renamed {
		if previous := s.staging[ev.OldRel]; previous != nil {
			switch {
			case previous.MoveScheduled || previous.Op == watcher.RenameUncertain:
				ev.Op = watcher.RenameUncertain // never commit half an already scheduled chain
			case previous.Op == watcher.Added:
				delete(s.staging, ev.OldRel)
				// Keep the move until SVN proves the source was unpublished.
				// An initial import may have committed a stale Added entry.
			case previous.Op == watcher.Renamed:
				delete(s.staging, ev.OldRel)
				ev.OldRel, ev.IdentityVerified = previous.OldRel, previous.RenameVerified && ev.IdentityVerified
			default:
				delete(s.staging, ev.OldRel) // earlier modification/deletion travels with the move
			}
		}
	}
	it, ok := s.staging[key]
	if ok && ev.Op == watcher.RenameUncertain && s.acceptedIntentReplay(it, ev) {
		// The scanner may rediscover the same ambiguity after a restart.
		ev.Op = watcher.Added
	}
	if !ok {
		now := time.Now()
		it = &stageItem{Rel: ev.Rel, Abs: ev.Path, OldRel: ev.OldRel, RenameVerified: ev.IdentityVerified, IsDir: ev.Type == watcher.EntryDir, Op: ev.Op, FirstSeen: now, LastSeen: now}
		s.staging[key] = it
		return
	}
	// merge ops: Added+Modified -> Added, Modified+Added -> Added, Delete overrides, Renamed wins
	if s.nativeMover() != nil && ev.Op == watcher.Deleted && s.foldRemovedRenameLocked(key, it) {
		return
	}
	if s.nativeMover() != nil && (it.Op == watcher.Renamed || it.Op == watcher.RenameUncertain) && (ev.Op == watcher.Added || ev.Op == watcher.Deleted) {
		it.Op = watcher.RenameUncertain
		it.LastSeen = time.Now()
		it.ver++
		return
	}
	switch ev.Op {
	case watcher.RenameUncertain:
		it.Op = watcher.RenameUncertain
		it.ResolutionID = ""
	case watcher.Deleted:
		it.Op = watcher.Deleted
		it.ResolutionID = ""
		it.OldRel = ""
	case watcher.Added:
		it.Op = watcher.Added
		it.OldRel = ""
	case watcher.Modified:
		if it.Op != watcher.Added && it.Op != watcher.Deleted && it.Op != watcher.Renamed && it.Op != watcher.RenameUncertain {
			it.Op = watcher.Modified
		}
	case watcher.Renamed:
		it.Op = watcher.Renamed
		it.ResolutionID = ""
		it.OldRel = ev.OldRel
		it.RenameVerified = ev.IdentityVerified
	}
	// refresh Abs/IsDir if needed
	it.Abs = ev.Path
	it.IsDir = (ev.Type == watcher.EntryDir)
	it.LastSeen = time.Now()
	it.ver++
}

type pendingEntry struct {
	item *stageItem
	ver  uint64
}

// ReconcileOwnedAccess restores the V1 owner's local edit permission, never
// a server reservation. Call only after a successful sync/HEAD observation;
// unknown identity cannot grant speculative RW. Per-path ownership includes
// guest-owned objects; other objects remain on the manual borrow path.
func (s *Service) ReconcileOwnedAccess(ctx context.Context, wc string) {
	if HasPendingLocalMutation(wc) {
		return
	}
	if s.AutoUnlockOwned == nil || s.RealmID == "" || (!s.PerPathOwnership && s.RealmID != s.OwnerRealmID) {
		return
	}
	err := s.AutoUnlockOwned(ctx, wc, s.RealmID)
	if ownCancellation(ctx, err) {
		return // Preserve the previous ownership state; stopping is not failed authorization.
	}
	s.mu.Lock()
	if err == nil {
		s.ownershipUnknownAt = time.Time{}
		s.ownershipUnknownReported = false
		s.mu.Unlock()
		return
	}
	// Ownership is unknown right after a start or an update, until the
	// server's projection for the new revision arrives; every poll retries.
	// Owner's production, 2026-09-25: each such moment reached the journal as
	// "LOCK-2106 · wymagane działanie użytkownika" although nothing was asked
	// of anybody. Only an unknown lasting past the grace is reported.
	var fault errcat.Fault
	transient := errors.As(err, &fault) && fault.Key == errcat.KeyPathOwnerUnavailable
	now := time.Now()
	if transient && s.ownershipUnknownAt.IsZero() {
		s.ownershipUnknownAt = now
	}
	quiet := transient && now.Sub(s.ownershipUnknownAt) < ownershipUnknownGrace
	reported := transient && s.ownershipUnknownReported
	if transient && !quiet && !reported {
		s.ownershipUnknownReported = true
	}
	s.mu.Unlock()
	if quiet || reported {
		s.Logger.Infof("autolock local access waits for path ownership: %v", err)
		return
	}
	s.Logger.Warnf("autolock local access: %v", err)
	if s.ErrSink != nil {
		s.ErrSink.Emit(errmap.Classify(err))
	}
}

// ownershipUnknownGrace is how long path ownership may stay unknown before
// the owned-access reconcile reports it: a few poll cycles and projection
// refreshes, never one start or update.
const ownershipUnknownGrace = 10 * time.Minute

func (s *Service) RequestPublish(ctx context.Context, wc, comment string) (int64, error) {
	if err := shout.ValidateComment(comment); err != nil {
		return 0, err
	}
	release, err := s.enterPublication(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	s.wcOpMu.Lock()
	defer s.wcOpMu.Unlock()
	s.mu.Lock()
	s.shoutComment = strings.TrimSpace(comment)
	s.shoutUsed = false
	s.publishRevision = 0
	if s.wc == "" {
		s.wc = wc
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.shoutComment = ""
		s.mu.Unlock()
	}()
	if err := s.tryCommitLocked(ctx, wc, true); err != nil {
		return 0, err
	}
	s.mu.Lock()
	used, rev := s.shoutUsed, s.publishRevision
	s.mu.Unlock()
	if !used {
		return 0, shout.ErrNothingToPublish
	}
	return rev, nil
}

func (s *Service) OpenNotices() ([]contract.Notice, error) {
	if s.wc == "" {
		return nil, nil
	}
	return shout.OpenNotices(s.wc)
}

// RecentNotices includes a bounded acknowledged tail for presentation while
// preserving every unread announcement.
func (s *Service) RecentNotices() ([]contract.Notice, error) {
	if s.wc == "" {
		return nil, nil
	}
	return shout.RecentNotices(s.wc, 20)
}

func (s *Service) AckNotice(id string) error {
	if s.wc == "" {
		return nil
	}
	return shout.Ack(s.wc, id)
}

type revisionLogger interface {
	LogMessages(ctx context.Context, target string, fromRev, toRev int64) ([]client.LogMessage, error)
}

func (s *Service) reconcileShouts(ctx context.Context, wc string) {
	if wc == "" || s.Cli == nil || s.intentPending(wc) {
		return
	}
	local, err := s.Cli.Revision(ctx, wc)
	if err != nil || local < 0 {
		return
	}
	var fetch shout.FetchLogs
	s.recordLastCommit(ctx, wc, local)
	if logger, ok := s.Cli.(revisionLogger); ok {
		fetch = func(from, to int64) ([]shout.LogEntry, error) {
			entries, err := logger.LogMessages(ctx, wc, from, to)
			if err != nil {
				return nil, err
			}
			out := make([]shout.LogEntry, 0, len(entries))
			for _, entry := range entries {
				out = append(out, shout.LogEntry{Revision: entry.Revision, Message: entry.Message})
			}
			return out, nil
		}
	}
	added, err := shout.Advance(wc, s.repoID, local, fetch, time.Now())
	if err != nil {
		s.Logger.Warnf("shout inbox: %v", err)
		return
	}
	for _, rec := range added {
		s.emit(contract.EvNoticeCreated, contract.NoticeCreatedPayload{NoticeID: rec.ID, Title: rec.Title})
	}
}

func (s *Service) tryCommit(ctx context.Context, wc string) error {
	return s.tryCommitMode(ctx, wc, false)
}

func (s *Service) enterPublication(ctx context.Context) (func(), error) {
	release, err := s.Admission.EnterContext(ctx)
	if err != nil {
		return nil, err
	}
	leave, err := s.Pause.Enter(ctx, s.repoID, true)
	if err != nil {
		release()
		return nil, err
	}
	return func() { leave(); release() }, nil
}

func (s *Service) tryCommitMode(ctx context.Context, wc string, force bool) error {
	release, err := s.enterPublication(ctx)
	if errors.Is(err, runtime.ErrSyncPaused) {
		if attempt, _ := ctx.Value(automaticBatchKey{}).(*automaticBatchAttempt); attempt != nil {
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	s.wcOpMu.Lock()
	defer s.wcOpMu.Unlock()
	err = s.tryCommitLocked(ctx, wc, force)
	if errors.Is(err, runtime.ErrSyncPaused) {
		return nil
	}
	return err
}

// Caller holds publication admission and wcOpMu. The shout comment cannot be
// consumed by an automatic commit or replaced by a second publish request.
func (s *Service) tryCommitLocked(ctx context.Context, wc string, force bool) (result error) {
	until := s.idlePollUntil
	s.idlePollUntil = time.Time{} // one use; manual attempts never inherit the shortcut
	if s.workingRecoveryRequired.Load() {
		return ErrWorkingCopyRecoveryPending
	}
	if HasPendingLocalMutation(wc) {
		return LocalMutationPendingError(wc)
	}
	if !s.workingCopyAvailable(wc) {
		return errors.New("working copy metadata is missing")
	}
	if a, _ := ctx.Value(automaticBatchKey{}).(*automaticBatchAttempt); a != nil && !force && !a.continuation &&
		time.Now().Before(until) && s.canSkipIdlePublication(ctx, wc) {
		return errIdlePublicationTick
	}
	if found, err := s.recoverCommit(ctx, wc); found || err != nil {
		return err
	}
	if s.SyncHeld != nil && s.SyncHeld() {
		return runtime.ErrSyncPaused
	}
	if err := s.reconcileReceivedDirectories(ctx, wc); err != nil {
		return err
	}
	if HasPendingWorkingCopyRecovery(wc) {
		return ErrWorkingCopyRecoveryPending
	}
	if err := s.repairOrphanedScheduledMoves(ctx, wc); err != nil {
		return err
	}
	if s.nativeMover() != nil {
		if err := s.foldStaleRemovedRenames(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	for _, it := range s.staging {
		if (it.RenameVerified || it.MoveScheduled) && s.nativeMover() == nil {
			s.mu.Unlock()
			return errors.New("native move intent is pending but native SVN is disabled; re-enable it before publication")
		}
		if it.Op == watcher.RenameUncertain {
			s.mu.Unlock()
			return s.reportIntentHold(time.Now())
		}
	}
	s.intentDiagnosticKey, s.intentDiagnosticAt = "", time.Time{}
	// snapshot and filter by latency & max batch
	now := time.Now()
	// A large backlog overrides the Modified debounce below, same as it
	// already accelerates stable modifications past the normal Window tick
	// (see watermarkState/BacklogFlushBytes) -- both exist to stop the
	// backlog from growing without bound, one by size and one by time, and
	// neither should block the other.
	var stagedBytes int64
	for _, it := range s.staging {
		if it.IsDir || it.Op == watcher.Deleted {
			continue
		}
		if fi, err := os.Stat(it.Abs); err == nil {
			stagedBytes += fi.Size()
		}
	}
	backlogHigh := s.Rules.BacklogFlushBytes > 0 && stagedBytes >= s.Rules.BacklogFlushBytes
	pending := make([]pendingEntry, 0, len(s.staging))
	for key, it := range s.staging {
		if it.Op == watcher.Deleted && s.nativeMover() != nil {
			dependent := false
			for _, move := range s.staging {
				if move.Op == watcher.Renamed && (move.OldRel == it.Rel || strings.HasPrefix(move.OldRel, it.Rel+"/")) {
					dependent = true
					break
				}
			}
			if dependent {
				continue
			} // publish file ancestry before deleting its old parent
		}
		if it.Op == watcher.Added {
			if _, err := os.Stat(it.Abs); errors.Is(err, os.ErrNotExist) {
				// Added and removed before publication is a cancelled addition,
				// not a deletion that should reach SVN. Nothing will ever
				// advance this path's activity entry past Pending, so forget
				// it instead of leaving it permanently stuck.
				delete(s.staging, key)
				s.forgetActivity(it.Rel)
				continue
			}
			if !force && now.Sub(it.FirstSeen) < s.Rules.NewLatency {
				continue
			}
		}
		if it.Op == watcher.Renamed && !it.MoveScheduled && !force && !backlogHigh && s.Rules.RenamedQuiet > 0 {
			// A file saved under a bad name is renamed and then moved to its
			// place within seconds, many times a day. Until the path is quiet
			// the rename stays a local intent: the next hop collapses into it
			// (addEventLocked) instead of finding half a chain already
			// scheduled in SVN. The ceiling keeps a busy path from waiting
			// forever.
			quiet := now.Sub(it.LastSeen) >= s.Rules.RenamedQuiet
			ceiling := now.Sub(it.FirstSeen) >= s.Rules.ModifiedMaxWait
			if !quiet && !ceiling {
				continue
			}
		}
		if it.Op == watcher.Modified && !force && !backlogHigh {
			// Debounce with a hard ceiling: a quiet period since the last
			// write absorbs a burst of saves into one commit, but it must
			// never reset indefinitely. A relay of writes closer together
			// than ModifiedQuiet would otherwise postpone the commit
			// forever, so ModifiedMaxWait (measured from the first
			// unconfirmed write, never reset) forces it regardless.
			quiet := now.Sub(it.LastSeen) >= s.Rules.ModifiedQuiet
			ceiling := now.Sub(it.FirstSeen) >= s.Rules.ModifiedMaxWait
			if !quiet && !ceiling {
				continue
			}
		}
		pending = append(pending, pendingEntry{it, it.ver})
	}
	shoutComment := s.shoutComment
	s.mu.Unlock()

	if len(pending) == 0 {
		if shoutComment != "" {
			return shout.ErrNothingToPublish
		}
		return nil
	}

	// size-adaptive interval: jeśli tiery są skonfigurowane, sprawdź czy minął wymagany odstęp
	if !force && !batchSeriesContinuation(ctx) && len(s.Rules.SizeTiers) > 0 {
		var totalBytes int64
		for _, it := range pending {
			if it.item.Op != watcher.Deleted {
				if fi, err := os.Stat(it.item.Abs); err == nil {
					totalBytes += fi.Size()
				}
			}
		}
		required := s.Rules.effectiveInterval(totalBytes)
		if required > 0 && !s.lastCommit.IsZero() && time.Since(s.lastCommit) < required {
			remaining := time.Until(s.lastCommit.Add(required)).Round(time.Second)
			s.Logger.Debugf("size-adaptive: %.1f MiB — czekam jeszcze %s (wymagany interwał %s)",
				float64(totalBytes)/(1<<20), remaining, required)
			return nil
		}
	}

	// Stable, two-dimensional batch plan. Directories cost no payload and no
	// file slot; svn add uses --depth empty, so they cannot expand behind us.
	if s.CheckPublication != nil {
		if err := s.CheckPublication(ctx); err != nil {
			return err
		}
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].item.Rel < pending[j].item.Rel })
	eligibleCount := len(pending)
	pending = selectBatch(pending, s.Rules.MaxBatchFiles, s.Rules.MaxBatchBytes)
	if attempt, _ := ctx.Value(automaticBatchKey{}).(*automaticBatchAttempt); attempt != nil {
		attempt.limited = len(pending) < eligibleCount
		attempt.commitsBefore = s.commitBatches.Load()
	}

	// wstępne listy
	var addPaths, delPaths, commitPaths []string
	var renamedItems []*stageItem
	for _, it := range pending {
		switch it.item.Op {
		case watcher.Added:
			addPaths = append(addPaths, it.item.Rel)
			commitPaths = append(commitPaths, it.item.Rel)
		case watcher.Modified:
			commitPaths = append(commitPaths, it.item.Rel)
		case watcher.Deleted:
			delPaths = append(delPaths, it.item.Rel)
		case watcher.Renamed:
			renamedItems = append(renamedItems, it.item)
			commitPaths = append(commitPaths, it.item.OldRel, it.item.Rel)
		}
	}

	var modifiedPaths []string
	for _, pe := range pending {
		if pe.item.Op == watcher.Modified {
			modifiedPaths = append(modifiedPaths, pe.item.Rel)
		}
	}

	// --- FILTR STAGINGU PRZEZ `svn status` ---
	all := append(append([]string{}, addPaths...), delPaths...)
	all = append(all, modifiedPaths...)
	for _, it := range renamedItems {
		all = append(all, it.OldRel, it.Rel)
	}
	all = dedup(all)
	if err := s.checkDownloadIntegrity(wc, all); err != nil {
		return err // Keep staging, source bytes and uncertain effects untouched.
	}
	if err := s.prepareAnchorMerge(ctx, wc, append(append([]string{}, addPaths...), modifiedPaths...)); err != nil {
		return err // No staging or remote publication on failed classification.
	}
	st, err := s.statusMap(ctx, wc, all)
	if err != nil {
		// Status is the proof used to classify every pending operation. An empty
		// map after a failed status call is not proof that any path is complete.
		// Preserve the whole batch for retry instead of manufacturing a no-op.
		return err
	}
	var normalPaths []string
	for _, rel := range all {
		if st[rel] == "normal" {
			normalPaths = append(normalPaths, rel)
		}
	}
	clean := s.cleanObservedPaths(ctx, wc, normalPaths)

	// Rename detection is content-based and may refer to a source retained only
	// in an old manifest. If that source is no longer versioned, degrade safely
	// to Added instead of letting an impossible svn delete block the whole drain.
	validRenamed := renamedItems[:0]
	for _, it := range renamedItems {
		if mover := s.nativeMover(); mover != nil {
			if !it.RenameVerified {
				return fmt.Errorf("native rename %s -> %s lacks identity evidence; legacy cached intent requires review", it.OldRel, it.Rel)
			}
			if !it.MoveScheduled && (st[it.OldRel] == "" || st[it.OldRel] == "unversioned") && st[it.Rel] == "unversioned" {
				// Verified physical identity, but no SVN source exists in this WC:
				// this is the first publication of a renamed, still-new file.
				s.mu.Lock()
				it.Op, it.OldRel, it.RenameVerified = watcher.Added, "", false
				s.mu.Unlock()
				addPaths = append(addPaths, it.Rel)
				continue
			}
			if st[it.OldRel] != "missing" && st[it.OldRel] != "deleted" {
				if (st[it.OldRel] == "" || st[it.OldRel] == "unversioned") && (st[it.Rel] == "normal" || st[it.Rel] == "modified") {
					complete, err := mover.VerifyCommittedMove(ctx, wc, it.OldRel, it.Rel)
					if err != nil {
						return fmt.Errorf("native rename commit recovery: %w", err)
					}
					if complete {
						s.Logger.Infof("native-move recovered committed pair: %s -> %s", it.OldRel, it.Rel)
						if s.OnPathsRemoved != nil {
							s.OnPathsRemoved([]string{filepath.Join(wc, filepath.FromSlash(it.OldRel))})
						}
						s.mu.Lock()
						it.Op, it.OldRel, it.MoveScheduled = watcher.Modified, "", false
						s.mu.Unlock()
						modifiedPaths = append(modifiedPaths, it.Rel)
						continue
					}
				}
				return fmt.Errorf("native rename %s -> %s has unsupported source status %q; publication held", it.OldRel, it.Rel, st[it.OldRel])
			}
			if len(existingPaths(wc, []string{it.Rel})) == 0 {
				return fmt.Errorf("native rename destination %s disappeared; publication held", it.Rel)
			}
			validRenamed = append(validRenamed, it)
			continue
		}
		switch st[it.OldRel] {
		case "normal", "modified", "missing", "deleted":
			validRenamed = append(validRenamed, it)
		default:
			s.Logger.Debugf("rename source %s is not versioned; treating %s as added", it.OldRel, it.Rel)
			addPaths = append(addPaths, it.Rel)
		}
	}
	renamedItems = validRenamed

	// A modification of a path SVN does not know is a new file: committing it
	// as a change fails with E200009 before anything is sent (CEMPKOWO-HALA,
	// 2026-09-25, which then held publication for recovery). Add it instead.
	keptModified := modifiedPaths[:0]
	for _, p := range modifiedPaths {
		if st[p] != "unversioned" {
			keptModified = append(keptModified, p)
			continue
		}
		s.Logger.Infof("publish %s as new: queued as modified, unknown to SVN", p)
		s.mu.Lock()
		for _, pe := range pending {
			if pe.item.Rel == p && pe.item.Op == watcher.Modified {
				pe.item.Op = watcher.Added
			}
		}
		s.mu.Unlock()
		addPaths = append(addPaths, p)
	}
	modifiedPaths = keptModified

	// ADD: tylko istniejące i unversioned. The existence check is repeated
	// immediately before staging to close the debounce/status race window.
	toSvnAdd := make([]string, 0, len(addPaths))
	alreadyAdded := make([]string, 0, len(addPaths))
	type reconciledPath struct {
		rel string
		op  watcher.OpType
	}
	var reconciled []reconciledPath
	// Only this working copy's own anchor makes placeholders that are not the
	// person's work. Under another provider - Nextcloud's virtual files with
	// the copy inside the Nextcloud folder - every file the person saves
	// becomes that provider's placeholder within seconds, fully on disk.
	// Treating those as anchor placeholders dropped every new file from
	// publication without a word (owner's production, 2026-09-25).
	anchored := cloudfiles.IsSyncRoot(wc)
	for _, p := range addPaths {
		info, err := os.Stat(filepath.Join(wc, filepath.FromSlash(p)))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				s.Logger.Debugf("cancel add %s (removed before publish)", p)
				s.removePendingIfUnchanged(p, pending)
				s.forgetActivity(p)
				continue
			}
			s.Logger.Warnf("skip add %s (stat: %v)", p, err)
			continue
		}
		// An Explorer anchor seeds its folder with placeholders named after
		// HEAD. They are the repository's own files not yet on this disk, not
		// new work: adding one would publish an empty copy and, on the way,
		// download it. It joins the copy only when someone opens it.
		abs := filepath.Join(wc, filepath.FromSlash(p))
		local, _ := cloudfiles.LocalState(abs)
		// Retained local CFAPI files may have been renamed/moved since their
		// last publication. Their bytes are real work, not seeded HEAD entries.
		recalls := cloudfiles.RecallsOnRead(info)
		switch placeholderAdd(anchored, (cloudfiles.IsPlaceholder(abs) || recalls) && !(anchored && local), cloudfiles.NotOnDisk(abs) || recalls) {
		case placeholderDrop:
			s.Logger.Debugf("skip add %s (placeholder not on this disk)", p)
			s.removePendingIfUnchanged(p, pending)
			s.forgetActivity(p)
			continue
		case placeholderWait:
			// Another provider holds its bytes elsewhere: reading it would
			// download it. It stays queued until it is back on this disk.
			s.reportForeignPlaceholderWait(p, pending)
			continue
		case placeholderAddIt:
			s.markPlaceholderWait(p, pending, false)
		}
		item := st[p]
		if item == "" && hasUnversionedAncestor(p, st) && anchored && placeholderAncestor(wc, p) {
			// A new file saved inside a folder that is still a placeholder
			// would make FileES add that folder - which already exists on the
			// server. It waits until the folder itself is brought in.
			s.Logger.Warnf("defer add %s (inside a folder not yet on this disk)", p)
			continue
		}
		if item == "unversioned" || (item == "" && hasUnversionedAncestor(p, st)) {
			toSvnAdd = append(toSvnAdd, p)
		} else if item == "added" {
			alreadyAdded = append(alreadyAdded, p)
			s.Logger.Debugf("skip svn add %s (already staged)", p)
		} else if item == "modified" {
			// The watcher can report Added for a downloaded file that the
			// user edited before event processing. SVN already owns the path;
			// publish the local modification rather than trying to add it.
			modifiedPaths = append(modifiedPaths, p)
			s.mu.Lock()
			for _, pe := range pending {
				if pe.item.Rel == p {
					pe.item.Op = watcher.Modified
				}
			}
			s.mu.Unlock()
		} else if item == "normal" && clean[p] {
			// Normal proves no outgoing work, not who published or at which
			// revision. A download and a recovered local commit look the same
			// here: reconcile without manufacturing publication history.
			s.Logger.Debugf("skip add %s (status=%s)", p, item)
			s.alreadyAccepted.Add(1)
			s.removePendingIfUnchanged(p, pending)
			reconciled = append(reconciled, reconciledPath{rel: p, op: watcher.Added})
		} else {
			// Empty and unknown statuses are inconclusive. In particular this can
			// happen when a never-published file is renamed while its surrounding
			// directory is being split across batches. Never acknowledge an add
			// merely because SVN did not describe it in this status response.
			s.Logger.Debugf("defer add %s (status=%s)", p, item)
		}
	}
	toSvnAdd = dedup(toSvnAdd)
	addPaths = dedup(append(toSvnAdd, alreadyAdded...))

	// MODIFY: a clean local path needs reconciliation, not another commit.
	// Neither a no-op nor remote HEAD proves a local publication receipt.
	toCommitModified := make([]string, 0, len(modifiedPaths))
	for _, p := range modifiedPaths {
		if st[p] == "normal" && clean[p] {
			s.Logger.Debugf("skip modify %s (status=%s)", p, st[p])
			s.removePendingIfUnchanged(p, pending)
			reconciled = append(reconciled, reconciledPath{rel: p, op: watcher.Modified})
			continue
		}
		toCommitModified = append(toCommitModified, p)
	}
	modifiedPaths = toCommitModified

	for _, p := range reconciled {
		s.recordReconciled(p.rel, p.op)
	}

	// DELETE: rozróżnij systemowe usunięcia (missing) od już zestejdżowanych (deleted)
	var toSvnDelete, alreadyStaged []string
	var collision error
	// Preserve the refusal as a user-visible fault, even when unrelated paths
	// can publish. A filtered empty batch is not a successful recovery.
	defer func() { result = errors.Join(result, collision) }()
	for _, p := range delPaths {
		switch st[p] {
		case "missing", "normal", "modified":
			if reason := s.absenceExplainedByPlatform(ctx, wc, p, st[p]); reason != "" {
				if collision == nil {
					collision = errcat.New("sync.case_collision", map[string]string{"path": p},
						fmt.Errorf("%s: %s", p, reason))
				}
				continue
			}
			toSvnDelete = append(toSvnDelete, p)
		case "deleted":
			alreadyStaged = append(alreadyStaged, p)
			s.Logger.Debugf("skip svn delete %s (already staged)", p)
		default:
			// Never actually reached SVN (e.g. added, then deleted again before
			// its first commit) -- nothing will ever advance this path's
			// activity entry past Pending, so forget it instead of leaving a
			// permanently stale "Oczekuje na wysyłkę".
			s.Logger.Debugf("skip delete %s (status=%s)", p, st[p])
			s.removePendingIfUnchanged(p, pending)
			s.forgetActivity(p)
		}
	}
	delPaths = append(toSvnDelete, alreadyStaged...)

	// Rebuild from the filtered operation lists. Never retain a path merely
	// because it appeared in the pre-filter snapshot.
	//
	// Additions and modifications are re-checked for existence here, at the
	// last moment before the commit, because the snapshot they come from can
	// be minutes old. The watcher is deliberately slow to believe a file is
	// gone - DeletedDebounce withholds a deletion for ten minutes so a
	// transient absence is not committed as one - and that caution is only
	// half a guarantee: it stops a vanished file being reported as deleted
	// while doing nothing to stop the stale "it changed" record from being
	// acted on. Between the second minute and the tenth, the batch carries a
	// path the watcher already suspects is gone.
	//
	// Measured 2026-09-03 on live work: a released PDF was seen once at
	// 14:53:22, removed, and the commit two minutes later failed the whole
	// batch with E200009 "is not under version control". The path stayed in
	// the cache and every retry failed the same way, holding 32 MB of real
	// drawings behind one file that no longer existed.
	//
	// Deletions are deliberately not filtered: not existing is the whole point
	// of them, and dropping them here would silently stop FileES from ever
	// publishing a removal.
	commitPaths = commitPaths[:0]
	publishableAdds, addAncestors := publishableAddsAndParents(wc, addPaths)
	commitPaths = append(commitPaths, publishableAdds...)
	commitPaths = append(commitPaths, publishable(wc, modifiedPaths)...)
	commitPaths = append(commitPaths, delPaths...)
	// Renames get the same question, asked the right way round. The source is
	// meant to be gone - that is what a rename is - so it cannot be checked for
	// existence; the destination must be there, and if it is not then nothing
	// arrived and this is not a rename at all.
	//
	// Word saves a document by writing a temporary file, deleting the original
	// and renaming over it, which the watcher reasonably reads as a rename. If
	// the document moves again before the commit runs, the destination is gone
	// and svn commit fails the whole batch on a path it never knew - which is
	// what happened to ST-00.01_Wymagania-ogolne.docx at 17:18 on 2026-09-03,
	// minutes after the same shape was fixed for plain additions in r779 and
	// left unfixed here.
	//
	// Dropping the pair rather than half of it: the next scan sees whatever is
	// actually on disk, and a genuine disappearance becomes a deletion once
	// DeletedDebounce is satisfied. Committing a half-rename would invent a
	// history nobody performed.
	publishableRenames, renameAncestors := publishableRenamesAndParents(wc, renamedItems)
	renamedItems = publishableRenames
	for _, it := range renamedItems {
		commitPaths = append(commitPaths, it.OldRel, it.Rel)
	}
	// svn add --parents schedules missing ancestors, but svn commit does not
	// automatically include those scheduled directories when only a child is
	// named. Close every added destination over its parents so a file-limited
	// batch is still a valid repository transaction.
	// Expand ancestry only for destinations that survived the final existence
	// check. Using the stale pre-filter add list can manufacture a directory-only
	// transaction after a file is moved/deleted during debounce: SVN then makes
	// no revision and durable receipt recovery holds forever waiting for it.
	commitPaths = append(commitPaths, addAncestors...)
	commitPaths = append(commitPaths, renameAncestors...)
	commitPaths = dedup(commitPaths)
	// --- KONIEC FILTRA ---

	if len(commitPaths) == 0 {
		return nil
	}

	// rate-limited shout
	if s.Rules.ShoutPatterns != nil && time.Since(s.lastShout) >= s.Rules.RateLimitShout {
		for _, p := range commitPaths {
			if s.Rules.ShoutPatterns.MatchString(p) {
				_ = s.makeNotice(wc, fmt.Sprintf("Pending commit: %d paths", len(commitPaths)), strings.Join(commitPaths, "\n"))
				s.lastShout = time.Now()
				break
			}
		}
	}

	// gates
	if s.HostGate != nil {
		release, err := s.HostGate.Acquire(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	if s.RepoMtx != nil {
		unlock, err := s.RepoMtx.Lock(ctx, s.RepoURL)
		if err != nil {
			return err
		}
		defer unlock()
	}

	var protected []string
	for _, pe := range pending {
		if pe.item.Op == watcher.Modified {
			protected = append(protected, pe.item.Abs)
		}
	}
	for _, rel := range delPaths {
		for _, pe := range pending {
			if pe.item.Rel == rel && !pe.item.IsDir {
				protected = append(protected, pe.item.Abs)
				break
			}
		}
	}
	for _, it := range renamedItems {
		if !it.IsDir && it.OldRel != "" {
			protected = append(protected, filepath.Join(wc, filepath.FromSlash(it.OldRel)))
		}
	}
	endPublish := func() {}
	if s.SyncHeld != nil && s.SyncHeld() {
		return runtime.ErrSyncPaused
	}
	if s.BeginPublish != nil && len(protected) > 0 {
		var beginErr error
		endPublish, beginErr = s.BeginPublish(ctx, dedup(protected))
		if beginErr != nil {
			return fmt.Errorf("edit passport authorization: %w", beginErr)
		}
		defer endPublish()
	}

	// busy flag
	doneOperation := s.setOperation("commit")
	defer doneOperation()
	busy := filepath.Join(wc, ".filees", "state", "commit.busy")
	if err := s.writeStateString(busy, fmt.Sprintf("ts_start=%d\npid=%d\nrepo=%s\n", time.Now().Unix(), os.Getpid(), s.RepoURL)); err == nil {
		defer os.Remove(busy)
	}

	// staging
	if err := s.checkDownloadIntegrity(wc, commitPaths); err != nil {
		return err
	}
	if len(toSvnAdd) > 0 {
		if out, err := s.Cli.Add(ctx, wc, toSvnAdd); err != nil {
			return fmt.Errorf("svn add failed: %w\n%s", err, out)
		}
	}
	if s.Rules.NeedsLock {
		if files := regularPaths(wc, toSvnAdd); len(files) > 0 {
			if out, err := s.Cli.PropSet(ctx, wc, "svn:needs-lock", "*", files); err != nil {
				return fmt.Errorf("svn propset needs-lock: %w\n%s", err, out)
			}
		}
	}
	// A directory can become mixed-revision after earlier batches commit
	// changes to its descendants. Refresh only the directory node before
	// scheduling its removal. --depth empty cannot restore missing children.
	var deleteDirs []string
	for _, p := range toSvnDelete {
		if pendingPathIsDir(p, pending) {
			deleteDirs = append(deleteDirs, p)
		}
	}
	if len(deleteDirs) > 0 {
		out, err := s.Cli.UpdateDepthEmpty(ctx, wc, deleteDirs)
		if err != nil {
			return fmt.Errorf("svn update deleted directories: %w\n%s", err, out)
		}
		if conflicts, valid := client.UpdateConflicts(out); valid && len(conflicts) > 0 {
			return fmt.Errorf("svn update deleted directories has conflicts: %s", strings.Join(conflicts, ", "))
		}
	}
	if len(toSvnDelete) > 0 {
		if out, err := s.Cli.Delete(ctx, wc, toSvnDelete); err != nil {
			s.Logger.Warnf("svn delete failed: %v\n%s", err, out)
		}
	}
	for _, it := range renamedItems {
		if mover := s.nativeMover(); mover != nil {
			if s.cachePath == "" {
				return errors.New("native rename requires durable commit cache")
			}
			if err := s.saveCacheChecked(); err != nil {
				return fmt.Errorf("persist native rename intent: %w", err)
			}
			// New destination directories are added non-recursively, never copied
			// with their children; the actual file goes only through native move.
			for _, parent := range parentPaths(it.Rel) {
				if _, err := s.Cli.Add(ctx, wc, []string{parent}); err != nil {
					// Add may report already versioned. Verify before continuing.
					ps, statusErr := s.statusMap(ctx, wc, []string{parent})
					if statusErr != nil || (ps[parent] != "normal" && ps[parent] != "modified" && ps[parent] != "added") {
						return fmt.Errorf("native rename parent %s: %w", parent, err)
					}
				}
			}
			if _, err := mover.RecordMove(ctx, wc, it.OldRel, it.Rel); err != nil {
				return err
			}
			s.mu.Lock()
			it.MoveScheduled = true
			s.mu.Unlock()
			if err := s.saveCacheChecked(); err != nil {
				return fmt.Errorf("persist scheduled native move: %w", err)
			}
			continue // preserve existing properties; never delete/add or reset needs-lock
		}
		if out, err := s.Cli.Delete(ctx, wc, []string{it.OldRel}); err != nil {
			s.Logger.Warnf("svn delete (rename src) %s: %v\n%s", it.OldRel, err, out)
		}
		if out, err := s.Cli.Add(ctx, wc, []string{it.Rel}); err != nil {
			s.Logger.Warnf("svn add (rename dst) %s: %v\n%s", it.Rel, err, out)
		}
		if s.Rules.NeedsLock && !it.IsDir {
			if out, err := s.Cli.PropSet(ctx, wc, "svn:needs-lock", "*", []string{it.Rel}); err != nil {
				return fmt.Errorf("svn propset rename destination: %w\n%s", err, out)
			}
		}
	}
	if s.Rules.LockFirst && len(commitPaths) > 0 {
		if out, err := s.Cli.Lock(ctx, wc, commitPaths); err != nil {
			if client.IsNetworkError(err) {
				s.goOffline(fmt.Errorf("publication lock: %w", err))
				return fmt.Errorf("svn lock: %w", err)
			}
			entry := errmap.Classify(err)
			s.Logger.Warnf("svn lock failed [%s]: %v\n%s", entry.Code, err, out)
			s.ErrSink.Emit(entry)
		}
	}

	// commit
	uid := s.UUID
	if uid == "" {
		uid = "unknown"
	}
	msg := fmt.Sprintf("Auto-commit by FileES client %s: %d paths", uid, len(commitPaths))
	if shoutComment != "" {
		msg = shout.Format(shoutComment)
	}
	commitSet := make(map[string]struct{}, len(commitPaths))
	for _, rel := range commitPaths {
		commitSet[rel] = struct{}{}
	}
	var activityItems []*stageItem
	for _, pe := range pending {
		if _, ok := commitSet[pe.item.Rel]; ok && !pe.item.IsDir {
			activityItems = append(activityItems, pe.item)
			s.recordActivity(pe.item.Rel, pe.item.Op, activity.Publishing, 0, "")
		}
	}
	var (
		out               string
		confirmedRevision int64
		exactReceipt      bool
	)
	if committer, ok := s.Cli.(client.TransactionCommitter); ok {
		return s.commitDurable(ctx, wc, committer, commitPaths, msg, shoutComment, pending)
	} else if committer, ok := s.Cli.(revisionCommitter); ok {
		exactReceipt = true
		out, confirmedRevision, err = committer.CommitWithRevision(ctx, wc, s.RepoURL, commitPaths, msg, s.Rules.NeedsLock)
	} else if s.Rules.NeedsLock {
		out, err = s.Cli.CommitKeepLocks(ctx, wc, commitPaths, msg)
	} else {
		out, err = s.Cli.Commit(ctx, wc, commitPaths, msg)
	}
	if err != nil {
		ts := time.Now()
		entry := errmap.Classify(err)
		if client.IsNetworkError(err) {
			// Transient: the same batch will be retried once connectivity
			// returns, so the activity feed should keep showing it as queued.
			for _, item := range activityItems {
				s.recordActivity(item.Rel, item.Op, activity.Pending, 0, "")
			}
			s.goOffline(fmt.Errorf("publication commit: %w", err))
		} else {
			s.ErrSink.EmitAt(ts, entry)
			// Not a connectivity problem: retrying the identical batch will
			// fail identically. Surface it as failed with a link to the
			// error.list entry instead of leaving it looking merely queued.
			errorID := ts.UTC().Format(time.RFC3339) + ":" + string(entry.Code)
			for _, item := range activityItems {
				s.recordActivity(item.Rel, item.Op, activity.Failed, 0, errorID)
			}
		}
		return fmt.Errorf("svn commit: %w\n%s", err, out)
	}
	if exactReceipt && confirmedRevision == 0 {
		// Null proves no publication. Never attribute somebody else's HEAD
		// to this attempt; only clean-path reconciliation can retire edits.
		for _, item := range activityItems {
			s.recordActivity(item.Rel, item.Op, activity.Pending, 0, "")
		}
		s.reconcileCleanPending(ctx, wc)
		return nil
	}
	s.goOnline()
	s.lastCommit = time.Now()
	s.commitBatches.Add(1)

	// head.rev + commit event. The real exec client returns an exact receipt
	// identified by a transaction-specific revision property. Test doubles and
	// legacy clients fall back to the repository URL (never the mixed-revision
	// WC root); that fallback is intentionally less exact under concurrent
	// writers but cannot regress to a stale local base revision.
	if confirmedRevision == 0 {
		if rev, revErr := s.Cli.Revision(ctx, s.RepoURL); revErr != nil {
			s.Logger.Warnf("read confirmed repository revision after commit: %v", revErr)
		} else {
			confirmedRevision = rev
		}
	}
	if confirmedRevision > 0 {
		if shoutComment != "" {
			s.mu.Lock()
			s.shoutUsed = true
			s.publishRevision = confirmedRevision
			s.mu.Unlock()
			if err := shout.SaveLastSeen(wc, confirmedRevision); err != nil {
				s.Logger.Warnf("shout last_seen after publish: %v", err)
			}
		}
		head := filepath.Join(wc, ".filees", "state", "head.rev")
		_ = s.writeStateString(head, strconv.FormatInt(confirmedRevision, 10)+"\n")
		s.recordLastCommit(ctx, wc, confirmedRevision)
		if s.OnHeadRevision != nil {
			s.OnHeadRevision(confirmedRevision)
		}
		if s.OnLastSync != nil {
			s.OnLastSync(time.Now())
		}
		s.emit(contract.EvCommitCompleted, contract.CommitCompletedPayload{
			Revision: confirmedRevision, Paths: len(commitPaths),
		})
	}
	if confirmedRevision > 0 {
		for _, item := range activityItems {
			s.recordActivity(item.Rel, item.Op, activity.Published, confirmedRevision, "")
		}
	} else {
		for _, item := range activityItems {
			s.recordActivity(item.Rel, item.Op, activity.Pending, 0, "")
		}
	}

	// Cleanup staging only for operations represented in the successful commit.
	// `pending` also contains paths filtered or deferred above; deleting the
	// whole snapshot here would lose those paths whenever another member of the
	// same batch commits successfully.
	committed := make(map[string]struct{}, len(addPaths)+len(delPaths)+len(renamedItems))
	for _, p := range addPaths {
		committed[p] = struct{}{}
	}
	for _, p := range delPaths {
		committed[p] = struct{}{}
	}
	for _, it := range renamedItems {
		committed[it.Rel] = struct{}{}
	}
	for _, pe := range pending {
		if pe.item.Op == watcher.Modified {
			committed[pe.item.Rel] = struct{}{}
		}
	}

	s.mu.Lock()
	for _, pe := range pending {
		if _, ok := committed[pe.item.Rel]; !ok {
			continue
		}
		if cur, ok := s.staging[pe.item.Rel]; ok && cur == pe.item && cur.ver == pe.ver {
			delete(s.staging, pe.item.Rel)
		}
	}
	s.mu.Unlock()
	if s.OnPathsPublished != nil {
		var published []string
		for _, pe := range pending {
			if pe.item.Op == watcher.Modified {
				published = append(published, pe.item.Abs)
			}
		}
		s.OnPathsPublished(published)
	}
	if s.OnBatchPublished != nil {
		s.OnBatchPublished()
	}
	if s.OnPathsRemoved != nil {
		var removed []string
		for _, rel := range delPaths {
			for _, pe := range pending {
				if pe.item.Rel == rel && !pe.item.IsDir {
					removed = append(removed, pe.item.Abs)
					break
				}
			}
		}
		for _, item := range renamedItems {
			if !item.IsDir && item.OldRel != "" {
				removed = append(removed, filepath.Join(wc, filepath.FromSlash(item.OldRel)))
			}
		}
		s.OnPathsRemoved(removed)
	}
	return nil
}

// BlocksUpdate reports whether a working copy holds removals that svn update
// must not run over.
//
// It is not simply "are any paths missing", and the difference deadlocked two
// of the owner's live repositories for a day. The guard exists to protect a
// deletion the owner has made and FileES has not published yet: updating then
// would resurrect the file underneath him. A path FileES does not manage is
// never that deletion.
//
// The trap is specific and worth spelling out. Adding a pattern to the built-in
// ignores makes the scanner stop looking at those files - including at their
// disappearance - so nothing is ever reported for them again. Files already
// under version control when the pattern shipped keep being versioned, and svn
// keeps calling them missing the moment they go. Measured 2026-09-03: AutoCAD's
// .dwl and .dwl2 locks, committed at r16 minutes before r778 ignored them,
// vanished when the drawings were closed and left `svn status` permanently
// showing removals nobody could publish. Every poll deferred the update, so two
// working copies stopped receiving anything from the server at all - silently,
// in a product whose whole purpose is that they do not.
//
// Cleaning those paths out of the repository is a separate decision and stays
// the owner's. This only stops them holding the update lane shut.
func BlocksUpdate(wc string, entries []client.StatusEntry) bool {
	for _, entry := range entries {
		if entry.Item != "missing" {
			continue
		}
		// StatusEntry.Path is already relative to the working copy -
		// parseStatusXML relativises it - and only stays absolute when that
		// fails. Relativising a second time turns every ordinary entry into
		// nonsense, which is exactly what the first version of this did: every
		// path became unclassifiable, the safe branch fired, and the guard went
		// on deferring precisely as before while looking fixed.
		rel := entry.Path
		if filepath.IsAbs(rel) {
			relative, err := filepath.Rel(wc, rel)
			if err != nil {
				// Unrelatable: treat it as blocking rather than guess. Failing
				// towards the older behaviour keeps anything we cannot classify
				// on the safe side of a decision about the owner's files.
				return true
			}
			rel = relative
		}
		if strings.HasPrefix(rel, "..") {
			return true
		}
		if !filepolicy.IsBuiltinIgnored(filepath.ToSlash(rel)) {
			return true
		}
	}
	return false
}

// publishable drops what must never reach a commit: paths that have gone away,
// and paths the built-in policy ignores.
//
// The second half exists because ignoring was only ever applied when a file
// was first taken in. A file already under version control kept being
// published on every change, so the patterns did nothing for any working copy
// that already contained the clutter - which is every working copy that
// predates them.
//
// Measured 2026-09-03: .dwl and .dwl2, AutoCAD's lock files, were committed at
// r16 by this very client minutes after the patterns shipped. They stay in the
// repository at whatever revision last carried them - freezing them is the
// client's business, removing them is the owner's - but nothing new is
// published for them again.
func publishable(wc string, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range existingPaths(wc, paths) {
		if filepolicy.IsBuiltinIgnored(p) {
			continue
		}
		out = append(out, p)
	}
	return out
}

func publishableAddsAndParents(wc string, paths []string) ([]string, []string) {
	adds := publishable(wc, paths)
	var parents []string
	for _, path := range adds {
		parents = append(parents, parentPaths(path)...)
	}
	return adds, dedup(parents)
}

func publishableRenamesAndParents(wc string, items []*stageItem) ([]*stageItem, []string) {
	kept := make([]*stageItem, 0, len(items))
	var parents []string
	for _, item := range items {
		if len(existingPaths(wc, []string{item.Rel})) == 0 {
			continue
		}
		kept = append(kept, item)
		parents = append(parents, parentPaths(item.Rel)...)
	}
	return kept, dedup(parents)
}

// existingPaths keeps the paths still present on disk, whatever their kind.
//
// Deliberately Lstat and deliberately not IsRegular, unlike regularPaths just
// below: a directory or a symlink that is still there belongs in the commit,
// and only genuine disappearance is grounds for dropping a path. One file that
// went away must cost that file, never the batch it happened to travel in.
func existingPaths(wc string, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, err := os.Lstat(filepath.Join(wc, filepath.FromSlash(p))); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func regularPaths(wc string, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if info, err := os.Stat(filepath.Join(wc, filepath.FromSlash(p))); err == nil && info.Mode().IsRegular() {
			out = append(out, p)
		}
	}
	return out
}

func hasUnversionedAncestor(rel string, status map[string]string) bool {
	rel = strings.Trim(rel, "/")
	for {
		i := strings.LastIndex(rel, "/")
		if i < 0 {
			return false
		}
		rel = rel[:i]
		if status[rel] == "unversioned" {
			return true
		}
	}
}

func renameDestinations(items []*stageItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Rel)
	}
	return out
}

func parentPaths(rel string) []string {
	rel = strings.Trim(strings.TrimSpace(rel), "/")
	var out []string
	for {
		i := strings.LastIndex(rel, "/")
		if i < 0 {
			break
		}
		rel = rel[:i]
		out = append(out, rel)
	}
	return out
}

func pendingPathIsDir(rel string, entries []pendingEntry) bool {
	for _, pe := range entries {
		if pe.item.Rel == rel {
			return pe.item.IsDir
		}
	}
	return false
}

func selectBatch(entries []pendingEntry, maxFiles int, maxBytes int64) []pendingEntry {
	out := make([]pendingEntry, 0, len(entries))
	files := 0
	var bytes int64
	for _, pe := range entries {
		count := 0
		size := int64(0)
		if !pe.item.IsDir {
			count = 1
			if pe.item.Op != watcher.Deleted {
				if fi, err := os.Stat(pe.item.Abs); err == nil {
					size = fi.Size()
				}
			}
		}
		if count > 0 && files >= maxFiles {
			break
		}
		if size > 0 && bytes > 0 && bytes+size > maxBytes {
			break
		}
		out = append(out, pe)
		files += count
		bytes += size
	}
	return out
}

// watermarkState computes the payload and whether a non-forced attempt can
// make progress. An immature Added entry may cross the byte watermark while it
// is still being written, but it must not cause a status/commit attempt until
// it matures or another immediately actionable operation is present.
func (s *Service) watermarkState(now time.Time) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int64
	eligible := false
	for _, it := range s.staging {
		if it.Op != watcher.Added || now.Sub(it.FirstSeen) >= s.Rules.NewLatency {
			eligible = true
		}
		if it.IsDir || it.Op == watcher.Deleted {
			continue
		}
		if fi, err := os.Stat(it.Abs); err == nil {
			total += fi.Size()
		}
	}
	return total, eligible
}

func (s *Service) stagingLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.staging)
}

func (s *Service) drain(ctx context.Context, wc string) {
	for s.stagingLen() > 0 {
		before := s.stagingLen()
		if err := s.tryCommitMode(ctx, wc, true); err != nil {
			s.Logger.Warnf("shutdown drain stopped with %d pending entries: %v", before, err)
			return
		}
		after := s.stagingLen()
		if after >= before {
			s.Logger.Warnf("shutdown drain made no progress; preserving %d pending entries", after)
			return
		}
		if err := ctx.Err(); err != nil {
			s.Logger.Warnf("shutdown drain timeout with %d pending entries: %v", after, err)
			return
		}
	}
}

func (s *Service) removePendingIfUnchanged(rel string, pending []pendingEntry) {
	for _, pe := range pending {
		if pe.item.Rel != rel {
			continue
		}
		s.mu.Lock()
		if cur, ok := s.staging[rel]; ok && cur == pe.item && cur.ver == pe.ver {
			delete(s.staging, rel)
		}
		s.mu.Unlock()
		return
	}
}

func (s *Service) makeNotice(wc, title, body string) error {
	if s.Tickets == nil {
		return nil
	}
	uid := s.UUID
	if uid == "" {
		uid = "unknown"
	}
	_, err := s.Tickets.CreateNotice(wc, uid, title, body)
	return err
}

// --- commit cache ---

// cacheEntry is the JSON-serializable form of stageItem.
type cacheEntry struct {
	ResolutionID   string    `json:"resolution_id,omitempty"`
	Rel            string    `json:"rel"`
	Abs            string    `json:"abs"`
	OldRel         string    `json:"old_rel,omitempty"`
	RenameVerified bool      `json:"rename_verified,omitempty"`
	MoveScheduled  bool      `json:"move_scheduled,omitempty"`
	IsDir          bool      `json:"is_dir,omitempty"`
	Op             string    `json:"op"`
	FirstSeen      time.Time `json:"first_seen"`
	LastSeen       time.Time `json:"last_seen,omitempty"`
}

func opName(op watcher.OpType) string {
	switch op {
	case watcher.Added:
		return "added"
	case watcher.Modified:
		return "modified"
	case watcher.Deleted:
		return "deleted"
	case watcher.Renamed:
		return "renamed"
	case watcher.RenameUncertain:
		return "rename_uncertain"
	default:
		return "modified"
	}
}

func opFromName(s string) watcher.OpType {
	switch s {
	case "added":
		return watcher.Added
	case "deleted":
		return watcher.Deleted
	case "renamed":
		return watcher.Renamed
	case "rename_uncertain":
		return watcher.RenameUncertain
	default:
		return watcher.Modified
	}
}

func (s *Service) loadCache() {
	data, err := snapshotfile.ReadFile(s.cachePath)
	if err != nil {
		return
	} // no cache yet = normal on first run

	var entries []cacheEntry
	var receipts []intentReceipt
	if err := decodeIntentCache(data, &entries, &receipts); err != nil {
		s.Logger.Warnf("commit cache: parse error: %v — starting fresh", err)
		return
	}

	s.mu.Lock()
	s.intentReceipts = receipts
	for _, e := range entries {
		// Abs is a derived lookup path, not durable publication identity.
		// A verified move preserves cache bytes, so they may still name the
		// retired WC. Never interpret that missing old path as a cancelled add
		// (or read an unrelated occupant if the old location is reused).
		abs := e.Abs
		if s.wc != "" && safeIntentPath(e.Rel) {
			abs = filepath.Join(s.wc, filepath.FromSlash(e.Rel))
		}
		lastSeen := e.LastSeen
		if lastSeen.IsZero() {
			// Cache written before LastSeen existed, or never updated:
			// treat as no writes since the entry was first staged, which is
			// the safe (never-younger) assumption for the debounce check.
			lastSeen = e.FirstSeen
		}
		s.staging[e.Rel] = &stageItem{
			ResolutionID:   e.ResolutionID,
			Rel:            e.Rel,
			Abs:            abs,
			OldRel:         e.OldRel,
			RenameVerified: e.RenameVerified,
			MoveScheduled:  e.MoveScheduled,
			IsDir:          e.IsDir,
			Op:             opFromName(e.Op),
			FirstSeen:      e.FirstSeen,
			LastSeen:       lastSeen,
		}
	}
	s.mu.Unlock()

	if len(entries) > 0 {
		s.cacheResumed.Add(int64(len(entries)))
		s.Logger.Infof("commit cache: resumed %d pending entries", len(entries))
	}
}

func (s *Service) saveCache() {
	if s.cachePath == "" {
		return
	}
	if err := s.saveCacheChecked(); err != nil {
		s.Logger.Warnf("commit cache: save failed: %v", err)
	}
}

func (s *Service) saveCacheChecked() error {
	s.cacheSaveMu.Lock()
	defer s.cacheSaveMu.Unlock()
	if s.cachePath == "" || !s.workingCopyAvailable(s.wc) {
		return errors.New("commit cache is unavailable")
	}

	s.mu.Lock()
	entries := make([]cacheEntry, 0, len(s.staging))
	for _, it := range s.staging {
		entries = append(entries, cacheEntry{
			ResolutionID:   it.ResolutionID,
			Rel:            it.Rel,
			Abs:            it.Abs,
			OldRel:         it.OldRel,
			RenameVerified: it.RenameVerified,
			MoveScheduled:  it.MoveScheduled,
			IsDir:          it.IsDir,
			Op:             opName(it.Op),
			FirstSeen:      it.FirstSeen,
			LastSeen:       it.LastSeen,
		})
	}
	value := intentCacheValue(entries, s.intentReceipts)
	s.mu.Unlock()

	var err error
	if s.RequireSVNMetadata {
		err = atomicWriteJSONSliceInExistingDir(s.cachePath, value)
	} else {
		err = atomicWriteJSONSlice(s.cachePath, value)
	}
	return err
}

// foldRemovedRenameLocked handles a file that was renamed and then removed
// before the rename was published. Nothing about that is uncertain: what is
// left to publish is the removal of the original path, and a path that never
// reached SVN is dropped by the ordinary delete handling. Holding it as an
// uncertain intent blocked the queue for good, because intent resolution
// refuses any entry that carries a rename source. A move already scheduled in
// SVN metadata is not folded here - repairOrphanedScheduledMoves unschedules
// it first. Caller holds mu. Reports whether the entry was folded.
func (s *Service) foldRemovedRenameLocked(key string, it *stageItem) bool {
	if (it.Op != watcher.Renamed && it.Op != watcher.RenameUncertain) || it.MoveScheduled || it.OldRel == "" || it.IsDir {
		return false
	}
	for _, other := range s.staging {
		if other != it && other.OldRel == it.Rel {
			return false // moved on, not removed: the chain rules decide
		}
	}
	old := it.OldRel
	delete(s.staging, key)
	if _, exists := s.staging[old]; !exists {
		now := time.Now()
		s.staging[old] = &stageItem{Rel: old, Abs: filepath.Join(s.wc, filepath.FromSlash(old)), Op: watcher.Deleted, FirstSeen: now, LastSeen: now}
	}
	return true
}

// foldStaleRemovedRenames repairs a queue written before
// foldRemovedRenameLocked existed: an uncertain entry whose rename source and
// destination are both gone from disk is the removal of the original.
func (s *Service) foldStaleRemovedRenames() error {
	s.mu.Lock()
	folded := 0
	for key, it := range s.staging {
		if it.Op != watcher.RenameUncertain || it.MoveScheduled || it.OldRel == "" {
			continue
		}
		if _, err := os.Lstat(it.Abs); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(s.wc, filepath.FromSlash(it.OldRel))); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if s.foldRemovedRenameLocked(key, it) {
			folded++
		}
	}
	s.mu.Unlock()
	if folded == 0 {
		return nil
	}
	s.Logger.Infof("%d renamed-then-removed entries folded into removals of the original paths", folded)
	if s.cachePath != "" {
		if err := s.saveCacheChecked(); err != nil {
			return fmt.Errorf("persist folded removals: %w", err)
		}
	}
	return nil
}

// repairOrphanedScheduledMoves closes the race the rename quiet period cannot:
// a move scheduled in SVN metadata whose destination left the disk before the
// commit carried it (the owner moved the renamed file on). Such a pair can
// never commit, and the next hop was held as uncertain because half a chain was
// already scheduled. The pair is unscheduled in metadata only - nothing is
// restored to disk, nothing is asked of the server - and the queue is folded
// back to what happened: one verified move from the original path to the new
// one, or, without a verified next hop, a deletion of the original. Caller
// holds wcOpMu. A helper without the verb leaves the hold as it was.
func (s *Service) repairOrphanedScheduledMoves(ctx context.Context, wc string) error {
	unscheduler, ok := s.nativeMover().(client.MoveUnscheduler)
	if !ok {
		return nil
	}
	s.mu.Lock()
	type orphan struct{ rel, oldRel string }
	var orphans []orphan
	for _, it := range s.staging {
		if !it.MoveScheduled || it.IsDir || it.OldRel == "" {
			continue
		}
		if _, err := os.Lstat(it.Abs); errors.Is(err, os.ErrNotExist) {
			orphans = append(orphans, orphan{it.Rel, it.OldRel})
		}
	}
	s.mu.Unlock()
	sort.Slice(orphans, func(i, j int) bool { return orphans[i].rel < orphans[j].rel })
	for _, o := range orphans {
		if _, err := unscheduler.UnscheduleMove(ctx, wc, o.oldRel, o.rel); err != nil {
			return fmt.Errorf("unschedule orphaned move %s -> %s: %w", o.oldRel, o.rel, err)
		}
		now := time.Now()
		s.mu.Lock()
		scheduled := s.staging[o.rel]
		delete(s.staging, o.rel)
		var next *stageItem
		for _, candidate := range s.staging {
			if candidate.OldRel == o.rel && !candidate.MoveScheduled && !candidate.IsDir {
				next = candidate
				break
			}
		}
		switch {
		case next != nil && next.RenameVerified && scheduled != nil && scheduled.RenameVerified:
			next.OldRel, next.Op, next.ResolutionID = o.oldRel, watcher.Renamed, ""
			next.LastSeen = now
			next.ver++
		default:
			if next != nil {
				// Unverified hop: its source is no longer a scheduled node, so
				// the ordinary intent resolution can decide it.
				next.OldRel = ""
				next.ver++
			}
			if _, exists := s.staging[o.oldRel]; !exists {
				s.staging[o.oldRel] = &stageItem{Rel: o.oldRel, Abs: filepath.Join(wc, filepath.FromSlash(o.oldRel)), Op: watcher.Deleted, FirstSeen: now, LastSeen: now}
			}
		}
		s.mu.Unlock()
		s.Logger.Infof("orphaned scheduled move %s -> %s folded back into the local queue", o.oldRel, o.rel)
		if s.cachePath != "" {
			if err := s.saveCacheChecked(); err != nil {
				return fmt.Errorf("persist folded move: %w", err)
			}
		}
	}
	return nil
}

func (s *Service) nativeMover() client.MetadataMover {
	if mover, ok := s.Cli.(client.MetadataMover); ok && mover.MetadataMovesEnabled() {
		return mover
	}
	return nil
}

func (s *Service) workingCopyAvailable(wc string) bool {
	if !s.RequireSVNMetadata {
		return true
	}
	info, err := os.Stat(filepath.Join(wc, ".svn"))
	return err == nil && info.IsDir()
}

func (s *Service) writeStateString(path, data string) error {
	if !s.workingCopyAvailable(s.wc) {
		return errors.New("working copy metadata is missing")
	}
	if s.RequireSVNMetadata {
		return atomicWriteStringInExistingDir(path, data)
	}
	return atomicWriteString(path, data)
}

// atomicWriteJSONSlice writes v to path through a randomly named temporary file
// in the same directory. See atomicWriteString below for why the temporary name
// must not be derived from path.
func atomicWriteJSONSlice(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return atomicWriteJSONSliceInExistingDir(path, v)
}

func atomicWriteJSONSliceInExistingDir(path string, v any) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".filees-cache-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	// os.CreateTemp opens 0600; keep the mode these state files always had so
	// the only behavioural change here is the symlink fix.
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := snapshotfile.Replace(tmp, path); err != nil {
		return err
	}
	return durable.SyncDirectory(dir)
}

// --- helpers ---

// atomicWriteString writes data to path through a randomly named temporary file
// in the same directory. The temporary name must not be derived from path:
// these state files sit inside a synced working copy, so a collaborator can
// commit an svn:special symlink at a predictable "<path>.tmp" and have an
// ordinary svn update materialize it before the daemon writes. os.WriteFile
// follows symlinks and would overwrite the link's target with daemon-generated
// content; os.CreateTemp creates exclusively, under an unpredictable name.
// Rename replaces a symlink at the destination rather than following it.
func atomicWriteString(path string, data string) error {
	d := filepath.Dir(path)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	return atomicWriteStringInExistingDir(path, data)
}

func atomicWriteStringInExistingDir(path string, data string) error {
	d := filepath.Dir(path)
	f, err := os.CreateTemp(d, ".filees-state-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if _, err := f.WriteString(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return durable.SyncDirectory(d)
}

// dedup usuwa duplikaty ścieżek (REL, POSIX).
func dedup(in []string) []string {
	m := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, p := range in {
		if _, ok := m[p]; ok {
			continue
		}
		m[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

type placeholderAddAction int

const (
	placeholderAddIt placeholderAddAction = iota
	placeholderDrop
	placeholderWait
)

// placeholderAdd decides what a new path's Cloud Files state means. In an
// anchored copy a placeholder is a repository file not yet opened here, never
// new work. The caller excludes retained local FileES identities from that
// seed classification, including a renamed local file. Anywhere else it is
// another provider's (Nextcloud) and still the
// person's file: added when its bytes are on disk, kept waiting when not.
func placeholderAdd(anchored, placeholder, notOnDisk bool) placeholderAddAction {
	switch {
	case anchored && placeholder:
		return placeholderDrop
	case !anchored && notOnDisk:
		return placeholderWait
	default:
		return placeholderAddIt
	}
}

// placeholderAncestor reports whether a folder above rel is still a Cloud
// Files placeholder.
func placeholderAncestor(wc, rel string) bool {
	for dir := path.Dir(rel); dir != "." && dir != "/" && dir != ""; dir = path.Dir(dir) {
		if cloudfiles.IsPlaceholder(filepath.Join(wc, filepath.FromSlash(dir))) {
			return true
		}
	}
	return false
}

// statusMap pobiera mapę rel-path -> svn status item ("unversioned","normal","modified","missing",...).
// absenceExplainedByPlatform reports why a versioned path is absent from disk
// for a reason that is not a deletion, and returns "" when nothing explains it.
//
// The measured case, on Windows 2026-09-08: a repository may legitimately hold
// Plik.txt and plik.txt. svn checkout reports success, writes one of them, and
// the other is missing from the first second. Treated as a deletion, this
// client then publishes the removal of a file it never saw - a Windows user
// deletes another platform's work without doing anything at all.
//
// Only the unambiguous shape is refused: a sibling differing solely in case,
// present on disk, and itself versioned. Then the repository holds both paths
// and the absence is certainly a limit of this filesystem rather than an act.
// An unversioned sibling is deliberately not enough, because on a
// case-insensitive filesystem that is indistinguishable from the user renaming
// Plik.txt to plik.txt, which is a real edit and must publish.
//
// EqualFold is not Windows' case-folding table, and for a gate that refuses to
// create a path that difference would matter. Here it does not: this guard only
// ever declines to delete, so matching too eagerly withholds a publication and
// matching too rarely lets the old behaviour through. The error that costs
// somebody their file is the second one.
//
// Wider unrepresentable names - reserved devices, a trailing dot or space -
// belong to the same class and are left to implementation notes (not distributed)
// rather than guessed at here.
func (s *Service) absenceExplainedByPlatform(ctx context.Context, wc, rel, status string) string {
	if status != "missing" {
		return ""
	}
	// Subversion says the path is gone; if the operating system still resolves
	// it, the filesystem folded its name onto another entry. Those two facts
	// together are the whole test, and they measure this directory instead of
	// guessing from the OS: macOS folds by default, Windows can be told not to
	// per directory, and Linux mounts either way. Where the filesystem does
	// tell the two apart, a deletion beside a differing-only-in-case sibling is
	// an ordinary deletion and must publish - withholding it forever, with only
	// a warning in the log, is the same asymmetric caution this guard exists to
	// avoid.
	if _, err := os.Stat(filepath.Join(wc, filepath.FromSlash(rel))); err != nil {
		return ""
	}
	dir, base := path.Split(rel)
	entries, err := os.ReadDir(filepath.Join(wc, filepath.FromSlash(dir)))
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == base || !strings.EqualFold(name, base) {
			continue
		}
		sibling := path.Join(strings.TrimSuffix(dir, "/"), name)
		if dir == "" {
			sibling = name
		}
		siblingStatus, err := s.statusMap(ctx, wc, []string{sibling})
		if err != nil {
			return ""
		}
		switch siblingStatus[sibling] {
		case "", "unversioned":
			continue
		}
		return fmt.Sprintf("ścieżka jest nieobecna, bo %q zajmuje jej miejsce i różni się wyłącznie wielkością liter; "+
			"repozytorium zawiera obie, a ten system plików ich nie rozróżnia", sibling)
	}
	return ""
}

func (s *Service) statusMap(ctx context.Context, wc string, paths []string) (map[string]string, error) {
	out := make(map[string]string, len(paths))
	if len(paths) == 0 {
		return out, nil
	}
	st, err := s.Cli.Status(ctx, wc, paths)
	if err != nil {
		s.Logger.Warnf("svn status failed: %v", err)
		return nil, fmt.Errorf("svn status pending paths: %w", err)
	}
	for _, e := range st {
		// Upewnij się, że mamy POSIX (watcher emituje REL w POSIX)
		p := strings.ReplaceAll(e.Path, "\\", "/")
		// The native helper answers an absent, never-versioned path with an
		// explicit "none" row; the svn CLI simply left such a path out. Every
		// decision below was written for the CLI, where absence is "", so
		// "none" is recorded as absence. Without this a new file moved into a
		// new folder before its first commit held publication forever as a
		// rename with an "unsupported source status" (owner's desktop,
		// 2026-09-23, retried every 30 s).
		if e.Item == "none" {
			continue
		}
		out[p] = e.Item
	}
	return out, nil
}
