// Package actions dispatches tray intents to platform services and the daemon.
// It imports tray (for Intent types), app (for ViewModel and DaemonClient shape),
// and platform — never ipcclient or engine packages.
package actions

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filees/internal/gui/app"
	"filees/internal/gui/journal"
	"filees/internal/gui/platform"
	"filees/internal/gui/tray"
	"filees/pkg/localpin"
	"filees/pkg/portablepath"
	"filees/pkg/realmbranding"
)

// creationStatusPollInterval/creationStatusPollTimeout bound how long the GUI
// waits for a server-side outcome (attached/error) after CreateRepository
// returns. Provisioning runs entirely in the daemon's background queue, so a
// repository creation that fails after the "started" toast (e.g. a storage
// preflight rejection) would otherwise vanish without ever telling the user
// -- see finding on silent repo-create failures.
const (
	creationStatusPollInterval = 3 * time.Second
	creationStatusPollTimeout  = 15 * time.Minute
	// repositorySettleInterval paces the wait that keeps a progress window on
	// screen until the tray would stop showing the busy clock. It is shorter
	// than the lifecycle poll because it only reads an in-memory ViewModel.
	repositorySettleInterval = time.Second
)

// LockUnlocker is the narrow daemon surface required by the controller.
// app.DaemonClient satisfies this interface; the composition root supplies
// the concrete implementation so actions never imports ipcclient.
type LockUnlocker interface {
	Lock(ctx context.Context, repoID string, paths []string) (string, error)
	Unlock(ctx context.Context, repoID string, paths []string) (string, error)
}

// ReservationManager is the server-scoped, token-fenced surface used by the
// native reservation browser. The daemon remains the sole SVN caller.
type ReservationManager interface {
	ListReservations(context.Context, string) ([]app.Reservation, error)
	ReleaseReservation(context.Context, app.ReservationReleaseRequest) error
}

type LockReleaseManager interface {
	RequestLockRelease(context.Context, app.LockReleaseCreateRequest) error
	DismissLockRelease(context.Context, app.LockReleaseDecisionRequest) error
	AcceptLockRelease(context.Context, app.LockReleaseDecisionRequest) error
}

type RealmAliasManager interface {
	ClaimAlias(context.Context, string, string) error
}

type Activator interface {
	Pending(ctx context.Context) ([]ActivationTarget, error)
	Begin(ctx context.Context, invitation string) (ActivationTarget, error)
	Finish(ctx context.Context, target ActivationTarget, otp []byte) (ActivationResult, error)
	Resume(ctx context.Context, target ActivationTarget) (ActivationResult, error)
}

// ActivationTarget is derived from a validated invitation, never typed as a
// transport endpoint by the user.
type ActivationTarget struct {
	ServerID string
	Address  string
}

// DemoActivator is an Activator that can also start the invitation-less
// activation of the compiled-in demo server. It is separate so an Activator
// without a demo keeps satisfying the base contract.
type DemoActivator interface {
	BeginDemo(ctx context.Context, email string) (ActivationTarget, DemoRefusal, error)
}

// DemoRefusal is the demo server's answer when it will not send an OTP;
// RetryAfterMinutes is zero when the refusal is final.
type DemoRefusal struct {
	Code              string
	RetryAfterMinutes int
}

type ActivationResult struct {
	RealmID    string
	RealmAlias string
}

type RepositoryCreator interface {
	CreateRepository(ctx context.Context, serverID, displayName, localPath string) (operationID string, err error)
	// CreationStatus polls the outcome of a prior CreateRepository call.
	// state is the daemon's localrepo lifecycle state ("request_pending",
	// "attached", "error", ...); lastError is populated only once state
	// reaches "error".
	CreationStatus(ctx context.Context, operationID string) (state, lastError string, err error)
}

type RepositoryArchiveCreator interface {
	CreateRepositoryFromArchive(context.Context, string, string, string, string) (string, error)
}

// CreationProgressReader is the optional RepositoryCreator side of the
// initial publication's measured progress, read with the same poll.
type CreationProgressReader interface {
	CreationProgress(ctx context.Context, operationID string) (state, lastError string, progress *platform.ProgressMeasure, err error)
}

// CreationFaultReader preserves a durable domain key alongside diagnostics,
// without another poll or guessing identity from an English error string.
type CreationFaultReader interface {
	CreationFault(context.Context, string) (state, key, detail string, progress *platform.ProgressMeasure, err error)
}

type RepositoryAttacher interface {
	AttachRepository(ctx context.Context, serverID, repoID, localPath string) (operationID string, err error)
	AttachmentStatus(ctx context.Context, operationID string) (state, lastError string, err error)
}

// RepositoryAnchorCreator is an optional RepositoryAttacher extension: make a
// folder the Explorer anchor of a repository without a copy here.
type RepositoryAnchorCreator interface {
	CreateAnchor(ctx context.Context, serverID, repoID, localPath string) (operationID string, err error)
}

type RepositoryLocator interface {
	LocateRepository(ctx context.Context, serverID, repoID, existingLocalPath string) (operationID string, err error)
	// LocateStatus observes the durable outcome. A rejected locate returns to
	// "attached" with LastError set rather than entering lifecycle "error".
	LocateStatus(ctx context.Context, operationID string) (state, lastErrorKey, lastError string, err error)
}

type RepositoryRelocator interface {
	RelocateRepository(ctx context.Context, serverID, repoID, newLocalPath string) (operationID string, err error)
	RelocationStatus(ctx context.Context, operationID string) (state, lastError string, err error)
}

type RecoveryRepositoryRelocator interface {
	RelocateRecoveryRepository(context.Context, string, string, string) (string, error)
}

type RepositoryDetacher interface {
	DetachRepository(context.Context, string, string, bool) error
}

// LocalFolderDetacher is an optional RepositoryDetacher extension: detach and
// move the folder to the recycle bin ("Usuń również lokalny folder",
// 2026-09-28). discardUnpublished is the user's answer to the daemon's
// REPO-2013 question about unpublished local changes.
type LocalFolderDetacher interface {
	DetachRepositoryDeletingLocal(ctx context.Context, serverID, repoID string, discardUnpublished bool) error
}

type RepositoryLifecycleRepairer interface {
	RepairRepositoryLifecycle(context.Context, string, string, string, string) (string, error)
}

// RepositoryDumpLoader triggers LOAD_REPOSITORY_DUMP for a repository whose
// only history so far is the carrier commit the user just made
// (LOAD_REPOSITORY_DUMP_CONCEPT.md). No options are exposed here yet - the
// first pass always applies the shared ignore policy and keeps the full
// history.
type RepositoryDumpLoader interface {
	LoadDump(ctx context.Context, serverID, repoID string) error
}

type ServerDetacher interface {
	DetachServer(context.Context, string) error
}

// ServerForceDropper is implemented by a ServerDetacher that can also remove
// a server without its confirmation, offered only after DetachServer failed.
type ServerForceDropper interface {
	ForceDropServer(context.Context, string) error
}

type RealmGrantRecipient struct {
	RealmID string
	Alias   string
	Access  string
	State   string
}

type RealmGrantManager interface {
	ListRecipients(context.Context, string, string) ([]RealmGrantRecipient, error)
	SetVisibility(context.Context, string, string) error
	Grant(context.Context, string, string, string, string) error
	Revoke(context.Context, string, string, string) error
	// SetEditingPolicy switches one owned repository between plain
	// merge-on-commit and edit passports. It takes a bool rather than a policy
	// string so the GUI layer never has to know the wire vocabulary; the
	// adapter translates. Returns the policy the server actually stored.
	SetEditingPolicy(ctx context.Context, serverID, repoID string, lockRequired bool) (bool, error)
}

type RealmBrandingManager interface {
	PublicBranding(context.Context, string) (realmbranding.Branding, error)
	SetPublicBranding(context.Context, string, realmbranding.Branding) (realmbranding.Branding, error)
}

type SessionTimeoutManager interface {
	SetSessionTimeout(context.Context, string, int) (int, error)
}

type PublicShareObject struct {
	PublicID, RepoPath, DisplayName string
	Size                            *int64
}

type PublicShareSummary struct {
	InvitationMessage                                    string
	PublicURL                                            string
	ChannelID, Alias, Slug, State, SourceRoot, UpdatedAt string
	Recipients                                           []string
	PasswordProtected                                    bool
	DoNotFollow                                          *int64
	Objects                                              []PublicShareObject
}

type PublicShareDeclaration struct {
	ManageInvitations        bool
	InvitationMessage        string
	ResendInvitations        bool
	RepoID, SourceRoot, Slug string
	Recipients               []string
	Password                 []byte
	KeepPassword             bool
	DoNotFollow              *int64
	Objects                  []PublicShareObject
}

type PublicShareManager interface {
	ListPublicShares(context.Context, string, string) ([]PublicShareSummary, error)
	CreatePublicShare(context.Context, string, PublicShareDeclaration) error
	UpdatePublicShare(context.Context, string, string, PublicShareDeclaration) error
	RevokePublicShare(context.Context, string, string, string) error
	DeletePublicShare(context.Context, string, string, string) error
}

type PublicShareList struct {
	CanManageInvitations bool
	Shares               []PublicShareSummary
}

type PublicShareInvitationManager interface {
	ListPublicSharesWithInvitations(context.Context, string, string) (PublicShareList, error)
}

type UploadChannelSummary struct {
	InvitationMessage                                      string
	ChannelID, Alias, Slug, State, UploadRepoID, UpdatedAt string
	Recipients                                             []string
	RequireOTP                                             bool
}

type UploadChannelDeclaration struct {
	InvitationMessage                    string
	ManageInvitations, ResendInvitations bool
	AuthorityRepoID, Slug, Kind          string
	Recipients                           []string
	RequireOTP                           bool
}

type UploadChannelList struct {
	CanManageInvitations bool
	Channels             []UploadChannelSummary
}

type UploadChannelManager interface {
	ListUploadChannels(context.Context, string, string) (UploadChannelList, error)
	CreateUploadChannel(context.Context, string, UploadChannelDeclaration) error
	UpdateUploadChannel(context.Context, string, string, UploadChannelDeclaration) error
	RevokeUploadChannel(context.Context, string, string, string) error
	DeleteUploadChannel(context.Context, string, string, string) error
}

type QuarantineItem struct {
	UploadID, OriginalName, AVVerdict, ReceivedAt string
	Size                                          int64
	RemainingHours                                int
}

type QuarantineList struct {
	Items   []QuarantineItem
	Message string
}

type QuarantineFetch struct {
	UploadID, OriginalName string
	Payload                []byte
	RemainingHours         int
}

// ShelfLister reads what is waiting on one shelf. Listing only: content moves
// by svn checkout when the owner asks, never through this seam.
type ShelfLister interface {
	ListShelf(context.Context, string, string) (ShelfList, error)
}

type ShelfDownloader interface {
	ShelfFetch(context.Context, string, string, string, string, string, bool) (ShelfDownload, error)
	ShelfFetchStatus(context.Context, string) (ShelfDownload, error)
}

type ShelfDownload struct {
	OperationID, FetchID, UploadID, LocalPath, State, Error string
	Destination, ParentPath                                 string
	CanImport                                               bool
}

type ShelfList struct {
	ChannelID string
	Items     []ShelfItem
}

type ShelfItem struct {
	UploadID, RepoPath, OriginalName string
	Size                             int64
	Revision                         int64
	AcceptedAt                       string
}

type QuarantineManager interface {
	ListQuarantine(context.Context, string) (QuarantineList, error)
	HideQuarantine(context.Context, string, string) error
	FetchQuarantine(context.Context, string, string) (QuarantineFetch, error)
}

type RealmRemovalBeginRequest struct {
	ServerID, NotificationEmail, RecoveryDirectory string
	ErasureRequested                               bool
}
type RealmRemovalBeginResult struct {
	OperationID, RecoveryKitPath, ExpiresAt                    string
	ActiveClientCount, OwnedRepositoryCount, ForeignGrantCount int
}
type RealmRemovalConfirmResult struct {
	RecoveryKitPath, DownloadUntil, AdminGraceUntil string
	ArchiveCount                                    int
	ErasureRequested                                bool
	ErasureMaxDays                                  int
}
type RealmRemover interface {
	BeginRealmRemoval(context.Context, RealmRemovalBeginRequest) (RealmRemovalBeginResult, error)
	ConfirmRealmRemoval(context.Context, string, string, []byte, string) (RealmRemovalConfirmResult, error)
}
type RecoveryDownloader interface {
	DownloadRecovery(context.Context, string, string) ([]string, error)
}

type RecoveryDismisser interface {
	DismissRecovery(context.Context, string, string, string) error
}

type StackLifecycle interface {
	RestartFileES(context.Context) error
	ShutdownFileES(context.Context) error
}

type ShoutPublisher interface {
	BeginDraft(context.Context, string) (context.Context, func(), error)
	Publish(ctx context.Context, repoID, comment string) (int64, error)
}

type NoticeAcker interface {
	AckNotice(ctx context.Context, noticeID string) error
}

// MobilePairingLauncher owns the complete protected presentation of a mobile
// pairing token. Implementations may use the legacy helper or a native desktop
// window; the shared controller deliberately does not handle the secret.
type MobilePairingLauncher interface {
	Launch(ctx context.Context, serverID string) error
}

type Updater interface {
	UpdatePlan(context.Context) (*UpdatePlan, error)
	UpdateApply(context.Context) (*UpdateResult, error)
}

type UpdateChange struct{ Action, Path, Detail string }

type UpdatePlan struct {
	CurrentVersion, AvailableVersion, ReleaseID string
	Changes                                     []UpdateChange
	RestartRequired                             bool
}

type UpdateResult struct {
	InstalledVersion string
	RestartRequired  bool
}

type presentationError interface {
	error
	PresentationError() (code, severity, hint, message string)
	// PresentationDetails carries the structured fields belonging to the
	// message key. Only fields a known key defines may be read; anything else
	// is diagnostic text, not something to show a user.
	PresentationDetails() map[string]string
}

// Config wires the controller to its dependencies.
// Notifier and Reconnect may be nil; all other fields are required.
type Config struct {
	// GUI-only catalogue lookup. Never use for daemon messages or identifiers.
	Text func(key, fallback string) string
	// Plural answers the counted form of a catalogue entry for count; nil
	// keeps the Polish fallback.
	Plural func(key string, count int, fallback string) string
	// DomainText renders a daemon message from its key and structured
	// arguments. The daemon owns these sentences and serves them per locale,
	// so the composition supplies this hook rather than the controller
	// carrying a catalogue of its own. It never returns an empty string: a
	// key the catalogue does not carry still shows its code, because a gap
	// has to look like a gap.
	DomainText func(code, key string, details map[string]string) string
	// DomainHint renders a hint enum, or "" when the hint carries no
	// sentence. HintNone is silence by design.
	DomainHint         func(hint string) string
	Intents            <-chan tray.Intent
	ViewModel          func() app.ViewModel
	Opener             platform.FolderOpener
	Picker             platform.FilePicker
	FolderPicker       platform.FolderPicker
	Prompter           platform.Prompter
	RepositoryCreator  RepositoryCreator
	RepositoryAttacher RepositoryAttacher
	AnchorRepairer     AnchorRepairer
	// AnchorRepairSettle bounds the wait for the card after a repair; zero
	// means the default.
	AnchorRepairSettle   time.Duration
	RepositoryLocator    RepositoryLocator
	RepositoryRelocator  RepositoryRelocator
	RepositoryConverter  RepositoryConverter
	ExplorerShortcut     ExplorerShortcutManager
	RepositoryDetacher   RepositoryDetacher
	RepositoryRepairer   RepositoryLifecycleRepairer
	IntentResolver       IntentResolver
	ConflictReviewer     ConflictReviewer
	RepositoryDumpLoader RepositoryDumpLoader
	ServerDetacher       ServerDetacher
	RealmRemover         RealmRemover
	RecoveryDownloader   RecoveryDownloader
	RecoveryDismisser    RecoveryDismisser
	MobilePairer         MobilePairingLauncher
	// PinStore, if non-nil, offers PIN setup at the end of a successful
	// activation (see startActivation) - nil means the local-PIN feature is
	// disabled entirely (e.g. platform without a durable state root).
	PinStore             *localpin.Store
	Activator            Activator
	Updater              Updater
	Stack                StackLifecycle
	Notifier             platform.Notifier // nil → notifications silently dropped
	Locker               LockUnlocker
	Reservations         ReservationManager
	LockReleases         LockReleaseManager
	RealmAliases         RealmAliasManager
	RealmGrants          RealmGrantManager
	RealmBranding        RealmBrandingManager
	SessionTimeouts      SessionTimeoutManager
	PublicShares         PublicShareManager
	UploadChannels       UploadChannelManager
	Quarantine           QuarantineManager
	Shelf                ShelfLister
	ShelfBrowser         platform.ShelfBrowser
	Shouts               ShoutPublisher
	Notices              NoticeAcker
	UnportableRenamer    UnportableRenamer
	ReservationBrowser   platform.ReservationBrowser
	SettingsBrowser      platform.SettingsBrowser
	JournalBrowser       platform.JournalBrowser
	RealmGrantBrowser    platform.RealmGrantBrowser
	PublicShareBrowser   platform.PublicShareBrowser
	UploadChannelBrowser platform.UploadChannelBrowser
	QuarantineBrowser    platform.QuarantineBrowser
	HistoryBrowser       platform.HistoryBrowser
	ConsentPrompter      platform.ConsentPrompter
	// Progress renders the "still working" window for operations that keep
	// running after their dialog closes. nil → the window is simply skipped;
	// the operation itself is unaffected, because this surface never decides
	// anything.
	Progress  platform.ProgressPresenter
	Reconnect func() // nil → reconnect intent is a no-op
	// Refresh obtains a fresh daemon snapshot without reconnecting. It is used
	// after a successful mutation whose result changes tray eligibility.
	Refresh func()
	// ActionLifecycle starts renderer badges with a mutation and keeps them alive
	// until a subsequent full daemon snapshot projects the expected effect. Nil
	// preserves the legacy fire-and-refresh behaviour used without badges.
	ActionLifecycle interface {
		StartAction(app.PendingAction) bool
		AwaitActionProjection(string)
		FinishAction(string)
	}
	// PrepareRestart suppresses the intentional daemon disconnect before a
	// user-confirmed restart request reaches IPC. AbortRestart restores normal
	// notifications if that request is rejected.
	PrepareRestart func()
	AbortRestart   func()
	Restart        func() // called only after a successful apply requiring restart
	Shutdown       func() // called after daemon accepts a full-stack shutdown

	// CreationStatusPollInterval/CreationStatusPollTimeout override how often
	// and how long awaitCreationOutcome polls after a repository-create
	// request; zero means use the package defaults (tests may shrink these).
	CreationStatusPollInterval time.Duration
	CreationStatusPollTimeout  time.Duration
}

// Controller reads tray intents and dispatches them to platform and daemon
// operations. Platform I/O and IPC calls run in dedicated goroutines so that
// a slow or blocked operation never stalls intent delivery.
type Controller struct {
	cfg Config

	operationsMu  sync.Mutex
	operations    map[string]struct{}
	pendingMu     sync.Mutex
	pending       map[string]pendingAttachment
	actionSeq     atomic.Uint64
	tasks         countedTasks
	pauseRequests chan chan bool
}

type pendingAttachment struct {
	localPath   string
	operationID string
}

// New creates a Controller with the given configuration.
func New(cfg Config) *Controller {
	return &Controller{cfg: cfg, operations: make(map[string]struct{}), pending: make(map[string]pendingAttachment), pauseRequests: make(chan chan bool)}
}

// Run processes intents until ctx is cancelled or the intents channel closes.
func (c *Controller) Run(ctx context.Context) {
	defer c.tasks.Wait()
	paused := false
	for {
		select {
		case <-ctx.Done():
			return
		case reply := <-c.pauseRequests:
			// Dispatch and admission are serialized here. A parent task remains
			// counted while it starts a nested operation; operation keys alone
			// cannot prove that an IPC call or a dialog has finished.
			if !paused && len(c.cfg.Intents) == 0 && c.tasks.count.Load() == 0 {
				paused = true
			}
			reply <- paused
		case intent, ok := <-c.cfg.Intents:
			if !ok {
				return
			}
			if !paused {
				c.dispatch(ctx, intent)
			}
		}
	}
}

func (c *Controller) dispatch(ctx context.Context, intent tray.Intent) {
	switch intent.Kind {
	case tray.IntentOpenFolder:
		c.startOpenFolder(ctx, intent.RepoID)
	case tray.IntentLock:
		c.startLockUnlock(ctx, intent.RepoID, true, intent.ActionID)
	case tray.IntentUnlock:
		c.startLockUnlock(ctx, intent.RepoID, false, intent.ActionID)
	case tray.IntentReleaseReservation:
		c.startReservationRelease(ctx, intent.ReservationID, intent.ActionID)
	case tray.IntentRequestLockRelease:
		c.startLockReleaseRequest(ctx, intent.ReservationID)
	case tray.IntentDismissLockRelease:
		c.startLockReleaseDecision(ctx, intent.LockReleaseRequestID, false)
	case tray.IntentAcceptLockRelease:
		c.startLockReleaseDecision(ctx, intent.LockReleaseRequestID, true)
	case tray.IntentReconnect:
		if c.cfg.Reconnect != nil {
			c.cfg.Reconnect()
		}
	case tray.IntentActivate:
		c.startActivation(ctx)
	case tray.IntentActivateDemo:
		c.startDemoActivation(ctx)
	case tray.IntentSetRealmAlias:
		c.startRealmAlias(ctx, intent.ServerID)
	case tray.IntentServerInfo:
		c.startServerInfo(ctx, intent.ServerID)
	case tray.IntentResolveIntents:
		c.startResolveIntents(ctx, intent.ServerID, intent.RepoID)
	case tray.IntentReviewConflicts:
		c.startConflictReview(ctx, intent.ServerID, intent.RepoID)
	case tray.IntentResolveCommitRecovery:
		c.startResolveCommitRecovery(ctx, intent.ServerID, intent.RepoID)
	case tray.IntentSettings:
		c.startSettings(ctx, intent.ServerID, intent.RepoID)
	case tray.IntentJournal:
		c.startJournal(ctx)
	case tray.IntentRecoveries:
		c.startRecoverySettings(ctx)
	case tray.IntentDownloadRecovery:
		c.startRecoveryDownload(ctx, intent.RecoveryOperationID)
	case tray.IntentDismissRecovery:
		c.startRecoveryDismiss(ctx, intent.ServerID, intent.RepoID, intent.RecoveryOperationID)
	case tray.IntentRetryLifecycle:
		c.startRepairRepositoryLifecycle(ctx, intent.ServerID, intent.RepoID, "retry")
	case tray.IntentReservations:
		c.startReservations(ctx)
	case tray.IntentCreateRepository:
		c.startCreateRepository(ctx, intent.ServerID)
	case tray.IntentExplorerAdd:
		c.startExplorerAdd(ctx, intent.Path)
	case tray.IntentExplorerDetach:
		c.startExplorerDetach(ctx, intent.Path)
	case tray.IntentAttachRepository:
		c.startConnectRepositories(ctx, intent.ServerID, []string{intent.RepoID}, false)
	case tray.IntentCreateAnchor:
		c.startCreateAnchor(ctx, intent.ServerID, intent.RepoID)
	case tray.IntentRepairAnchor:
		c.startRepairAnchor(ctx, intent.ServerID, intent.RepoID)
	case tray.IntentPairMobileDevice:
		c.startPairMobileDevice(ctx, intent.ServerID)
	case tray.IntentUpdatePlan:
		c.startUpdate(ctx, false)
	case tray.IntentUpdateApply:
		c.startUpdate(ctx, true)
	case tray.IntentDetachRepository:
		c.startDetachRepository(ctx, intent.ServerID, intent.RepoID, false)
	case tray.IntentDeleteRepository:
		c.startDetachRepository(ctx, intent.ServerID, intent.RepoID, true)
	case tray.IntentDetachServer:
		c.startDetachServer(ctx, intent.ServerID)
	case tray.IntentRestartFileES:
		c.startStackLifecycle(ctx, true)
	case tray.IntentShutdownFileES:
		c.startStackLifecycle(ctx, false)
	case tray.IntentPauseSync, tray.IntentResumeSync:
		c.startSyncPause(ctx, intent.Kind)
	case tray.IntentPauseRepository, tray.IntentResumeRepository:
		c.startRepoPause(ctx, intent)
	case tray.IntentPublish:
		c.startPublish(ctx, intent.RepoID)
	case tray.IntentAckNotice:
		c.startAckNotice(ctx, intent.NoticeID)
	case tray.IntentManagePublicShares:
		c.startManagePublicShares(ctx, intent.ServerID, intent.RepoID, intent.ChannelID, true)
	case tray.IntentRevokePublicShare:
		c.startRevokePublicShare(ctx, intent.ServerID, intent.RepoID, intent.ChannelID)
	case tray.IntentRevokePublicShares:
		c.startRevokePublicShares(ctx, intent.ServerID, intent.ChannelIDs)
	case tray.IntentLocateFolder:
		c.startLocateRepository(ctx, intent.ServerID, intent.RepoID)
	case tray.IntentReviewQuarantine:
		c.startReviewQuarantine(ctx, intent.ServerID, intent.RepoID, true)
	case tray.IntentBrowseHistory:
		c.startBrowseHistory(ctx, intent.ServerID, intent.RepoID)
	case tray.IntentBrowseShelf:
		c.startBrowseShelf(ctx, intent.ServerID, intent.RepoID)
	case tray.IntentRenameUnportable:
		c.startRenameUnportable(ctx, intent.ServerID, intent.RepoID, intent.Path)
	}
}

func (c *Controller) startJournal(ctx context.Context) {
	vm := c.cfg.ViewModel()
	if c.cfg.JournalBrowser == nil || (!vm.CanListActivity() && !vm.CanListErrors()) || !c.beginOperation("journal") {
		return
	}
	entries := journal.Build(vm, journal.Texts{Chrome: c.uiText, Hint: c.hintLabel})
	rows := make([]platform.JournalDialogRow, 0, len(entries))
	for _, entry := range entries {
		rows = append(rows, platform.JournalDialogRow{
			Timestamp:  entry.ExactTime,
			Repository: entry.Repo,
			Summary:    entry.Summary,
			Details:    entry.Details,
			Severity:   entry.Severity,
			Emphasized: entry.Emphasized,
		})
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation("journal")
		err := c.cfg.JournalBrowser.ShowJournal(ctx, platform.JournalDialogRequest{
			Title: "Dziennik FileES",
			Text:  "Aktywność i błędy ze wszystkich lokalnych repozytoriów, od najnowszych.",
			Rows:  rows,
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			c.notify(ctx, platform.Notification{ID: "journal", Group: "journal", Title: c.uiText("feedback.n001", "Nie udało się otworzyć dziennika"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
		}
	}()
}

func (c *Controller) startSettings(ctx context.Context, serverID, repoID string) {
	vm := c.cfg.ViewModel()
	// A shelf is managed through its authoritative parent's channel list,
	// not through generic working-copy settings (attach/delete/archive).
	for _, repo := range vm.Repos {
		if repo.ID == repoID && repo.ServerID == serverID && repo.Purpose == "upload_shelf" && repo.ParentRepoID != "" {
			c.startManageUploadChannels(ctx, serverID, repo.ParentRepoID, true)
			return
		}
	}
	request, ok := c.settingsDialogRequest(vm, serverID, repoID)
	if !ok {
		return
	}
	key := "settings"
	if serverID != "" {
		key = "settings:" + serverID
	}
	if repoID != "" {
		key += ":" + repoID
	}
	c.showSettings(ctx, key, request)
}

// startRecoverySettings is intentionally a narrow global dialog, rather than
// a second instance-wide settings surface: recovery archives may outlive the
// activation that created them and therefore have no server submenu.
func (c *Controller) startRecoverySettings(ctx context.Context) {
	request, ok := recoverySettingsDialogRequest(c.cfg.ViewModel())
	if !ok {
		return
	}
	c.showSettings(ctx, "recoveries", request)
}

func (c *Controller) showSettings(ctx context.Context, operationKey string, request platform.SettingsDialogRequest) {
	if c.cfg.SettingsBrowser == nil || !c.beginOperation(operationKey) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(operationKey)
		result, err := c.cfg.SettingsBrowser.ShowSettings(ctx, request)
		if err != nil && ctx.Err() == nil {
			c.notify(ctx, platform.Notification{ID: operationKey, Group: operationKey, Title: c.uiText("feedback.n002", "Nie udało się otworzyć okna FileES"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			return
		}
		switch result.Action {
		case platform.SettingsDialogResolveIntents:
			c.startResolveIntents(ctx, result.ServerID, result.RepoID)
		case platform.SettingsDialogResolveCommitRecovery:
			c.startResolveCommitRecovery(ctx, result.ServerID, result.RepoID)
		case platform.SettingsDialogAddFolder:
			c.startCreateRepository(ctx, result.ServerID)
		case platform.SettingsDialogConnectRepos:
			// The native settings window closes before folder selection. Release
			// its de-duplication key now so the connect flow can reopen the
			// refreshed repository list after the last picker.
			c.endOperation(operationKey)
			c.startConnectRepositories(ctx, result.ServerID, result.RepoIDs, request.FocusRepoID == "")
		case platform.SettingsDialogLocateFolder:
			c.endOperation(operationKey)
			c.startLocateRepository(ctx, result.ServerID, result.RepoID)
		case platform.SettingsDialogMoveFolder:
			c.endOperation(operationKey)
			c.startMoveRepository(ctx, result.ServerID, result.RepoID)
		case platform.SettingsDialogConvertFolder:
			c.startWCConversion(ctx, result.ServerID, result.RepoID, "begin")
		case platform.SettingsDialogRetryConversion:
			c.startWCConversion(ctx, result.ServerID, result.RepoID, "retry")
		case platform.SettingsDialogRollbackConversion:
			c.startWCConversion(ctx, result.ServerID, result.RepoID, "rollback")
		case platform.SettingsDialogExplorerShortcut:
			c.startExplorerShortcut(ctx, result.ServerID, result.RepoID)
		case platform.SettingsDialogDetachFolder:
			c.startDetachRepository(ctx, result.ServerID, result.RepoID, false)
		case platform.SettingsDialogDeleteRepo:
			c.startDetachRepository(ctx, result.ServerID, result.RepoID, true)
		case platform.SettingsDialogLoadDump:
			c.startLoadDump(ctx, result.ServerID, result.RepoID)
		case platform.SettingsDialogRetryLifecycle:
			c.startRepairRepositoryLifecycle(ctx, result.ServerID, result.RepoID, "retry")
		case platform.SettingsDialogAbandonLifecycle:
			c.startRepairRepositoryLifecycle(ctx, result.ServerID, result.RepoID, "abandon")
		case platform.SettingsDialogManageGrants:
			c.startManageRealmGrants(ctx, result.ServerID, result.RepoID)
		case platform.SettingsDialogEditingPolicy:
			c.startSetEditingPolicy(ctx, result.ServerID, result.RepoID)
		case platform.SettingsDialogPublicShares:
			c.startManagePublicShares(ctx, result.ServerID, result.RepoID, "", false)
		case platform.SettingsDialogUploadChannels:
			c.startManageUploadChannels(ctx, result.ServerID, result.RepoID, false)
		case platform.SettingsDialogQuarantine:
			c.startReviewQuarantine(ctx, result.ServerID, result.RepoID, false)
		case platform.SettingsDialogBrowseHistory:
			c.startBrowseHistory(ctx, result.ServerID, result.RepoID)
		case platform.SettingsDialogRealmVisibility:
			c.startSetRealmVisibility(ctx, result.ServerID)
		case platform.SettingsDialogRealmBranding:
			c.startSetRealmBranding(ctx, result.ServerID)
		case platform.SettingsDialogRealmAlias:
			c.startRealmAlias(ctx, result.ServerID)
		case platform.SettingsDialogPairMobile:
			c.startPairMobileDevice(ctx, result.ServerID)
		case platform.SettingsDialogSessionTimeout:
			c.startSetSessionTimeout(ctx, result.ServerID)
		case platform.SettingsDialogDetachServer:
			c.startDetachServer(ctx, result.ServerID)
		case platform.SettingsDialogRemoveRealm:
			c.startRealmRemoval(ctx, result.ServerID)
		case platform.SettingsDialogDownloadRecovery:
			c.startRecoveryDownload(ctx, result.OperationID)
		}
	}()
}

func (c *Controller) startRecoveryDownload(ctx context.Context, operationID string) {
	key := "recovery-download:" + operationID
	if operationID == "" || c.cfg.RecoveryDownloader == nil || c.cfg.FolderPicker == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		var recovery *app.RecoveryViewModel
		for i := range vm.Recoveries {
			item := &vm.Recoveries[i]
			if item.OperationID == operationID {
				recovery = item
				break
			}
		}
		if recovery != nil && !recovery.CanDownload {
			c.reportActionError(ctx, key, c.uiText("feedback.n113", "Pobieranie archiwów jest niedostępne"), "Okno samodzielnego pobrania już minęło. Został kontakt z administratorem serwera.")
			return
		}
		folder, err := c.cfg.FolderPicker.PickFolder(ctx, platform.PickFolderRequest{Title: c.uiText("picker.archives", "Wybierz katalog dla archiwów repozytoriów")})
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.n114", "Nie udało się wybrać katalogu archiwów"), c.actionErrorBody(err))
			return
		}
		if folder.Cancelled {
			return
		}
		if !filepath.IsAbs(folder.Path) {
			c.reportActionError(ctx, key, c.uiText("feedback.n115", "Nie udało się pobrać archiwów"), "Wybrana ścieżka nie jest bezwzględna")
			return
		}
		paths, err := c.cfg.RecoveryDownloader.DownloadRecovery(ctx, operationID, filepath.Clean(folder.Path))
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.n115", "Nie udało się pobrać archiwów"), c.actionErrorBody(err))
			return
		}
		_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.archivesDownloaded", PresentationArgs: map[string]string{"body": strings.Join(paths, "\n")}, Title: "Archiwa repozytoriów pobrane", Text: strings.Join(paths, "\n")})
	}()
}

func (c *Controller) startRecoveryDismiss(ctx context.Context, serverID, repoID, operationID string) {
	key := "recovery-dismiss:" + operationID
	if serverID == "" || repoID == "" || operationID == "" || c.cfg.RecoveryDismisser == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		repo, ok := findRepo(vm, repoID)
		if !ok || repo.ServerID != serverID || !repo.ServerDeleted || !repo.RecoveryAvailable || repo.RecoveryOperationID != operationID || !vm.CanDismissRecovery() {
			return
		}
		name := firstNonBlank(repo.DisplayName, repo.ID)
		deadline := strings.TrimSpace(repo.RetainUntil)
		if parsed, err := time.Parse(time.RFC3339Nano, deadline); err == nil {
			deadline = parsed.Local().Format("02.01.2006 15:04")
		}
		text := "Archiwum „" + name + "” zniknie z tego klienta i nie będzie już dostępne do samodzielnego pobrania tutaj."
		presentationKey := "confirm.dismissArchive"
		if deadline != "" {
			presentationKey = "confirm.dismissArchiveDeadline"
			text += "\n\nSerwer nie usunie teraz danych: zachowa je zgodnie ze swoją polityką retencji, obecnie do " + deadline + "."
		} else {
			text += "\n\nSerwer nie usunie teraz danych: zachowa je zgodnie ze swoją polityką retencji."
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{
			PresentationKey: presentationKey, PresentationArgs: map[string]string{"name": name, "deadline": deadline},
			Title: "Usuń archiwum z tego klienta", Text: text,
			ConfirmText: "Usuń z listy", CancelText: "Anuluj",
		})
		if err != nil || !confirmed {
			return
		}
		latest := c.cfg.ViewModel()
		current, ok := findRepo(latest, repoID)
		if !ok || current.ServerID != serverID || !current.ServerDeleted || !current.RecoveryAvailable || current.RecoveryOperationID != operationID || !latest.CanDismissRecovery() {
			return
		}
		actionID := c.startProjectedAction(app.PendingAction{
			Kind: string(tray.IntentDismissRecovery), ServerID: serverID, RepoID: repoID,
			Label: c.uiText("pending.dismiss", "Usuwanie archiwum z listy"), ExpectedRecoveryDismissed: true,
		})
		if err := c.cfg.RecoveryDismisser.DismissRecovery(ctx, serverID, repoID, operationID); err != nil {
			c.finishProjectedAction(actionID)
			c.reportActionError(ctx, key, c.uiText("feedback.n116", "Nie udało się usunąć archiwum z listy"), c.actionErrorBody(err))
			return
		}
		c.awaitProjectedAction(actionID)
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n003", "Archiwum usunięte z tego klienta"), Body: name + c.uiText("feedback.retention", " — retencja serwera pozostaje bez zmian"), Urgency: platform.UrgencyNormal})
	}()
}

func (c *Controller) startRealmRemoval(ctx context.Context, serverID string) {
	key := "remove-realm:" + serverID
	if serverID == "" || c.cfg.RealmRemover == nil || c.cfg.Prompter == nil || c.cfg.ConsentPrompter == nil || c.cfg.FolderPicker == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		warning := "Ta operacja usunie z serwera repozytoria należące do Twojej strefy, cofnie granty i unieważni aktywacje wszystkich Twoich klientów — nie tylko tej instalacji. Lokalne pliki pozostaną na dysku."
		ok, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "confirm.removeRealm", Title: "Usuń mój udział FileES", Text: warning, ConfirmText: "Rozumiem, kontynuuj", CancelText: "Anuluj"})
		if err != nil || !ok {
			return
		}
		consent, err := c.cfg.ConsentPrompter.ConfirmConsent(ctx, platform.ConsentRequest{
			PresentationKey: "consent.realmRemoval",
			Title:           "Retencja i usunięcie danych",
			Text:            "Usunięcie udziału nie oznacza natychmiastowego usunięcia danych z kopii zapasowych i logów bezpieczeństwa.",
			RequiredText:    "Rozumiem, że dane mogą pozostać w backupach zgodnie z polityką retencji serwera.",
			OptionalText:    "Dodatkowo składam żądanie usunięcia wszystkich moich danych.",
		})
		if err != nil || consent.Cancelled || !consent.Required {
			return
		}
		email, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.notificationEmail", Title: "Adres do powiadomień", Text: "Kod OTP i powiadomienia o usunięciu danych zostaną wysłane na ten adres.", Placeholder: "email@example.com"})
		if err != nil || email.Cancelled || strings.TrimSpace(email.Value) == "" {
			return
		}
		directory, err := c.cfg.FolderPicker.PickFolder(ctx, platform.PickFolderRequest{Title: c.uiText("picker.recoveryKit", "Wybierz katalog dla pakietu odzyskiwania .fkr")})
		if err != nil || directory.Cancelled || !filepath.IsAbs(directory.Path) {
			return
		}
		begin, err := c.cfg.RealmRemover.BeginRealmRemoval(ctx, RealmRemovalBeginRequest{
			ServerID: serverID, NotificationEmail: strings.TrimSpace(email.Value),
			RecoveryDirectory: filepath.Clean(directory.Path), ErasureRequested: consent.Optional,
		})
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.n117", "Nie udało się rozpocząć usuwania udziału"), c.actionErrorBody(err))
			return
		}
		otpText := fmt.Sprintf("Kod wysłano e-mailem. Potwierdzenie usunie %d repozytoriów, cofnie %d grantów i unieważni %d aktywacji klientów. Przygotowanie dumpów może potrwać — nie zamykaj FileES. Jeśli to nie Ty rozpocząłeś operację, zignoruj wiadomość i skontaktuj się z administratorem serwera.", begin.OwnedRepositoryCount, begin.ForeignGrantCount, begin.ActiveClientCount)
		otp, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "form.removeRealmOTP", PresentationArgs: map[string]string{"repos": strconv.Itoa(begin.OwnedRepositoryCount), "grants": strconv.Itoa(begin.ForeignGrantCount), "clients": strconv.Itoa(begin.ActiveClientCount)}, Title: "Potwierdź usunięcie udziału kodem OTP", Text: otpText, Placeholder: "Kod OTP", Secret: true})
		if err != nil || otp.Cancelled || strings.TrimSpace(otp.Value) == "" {
			return
		}
		secret := []byte(strings.TrimSpace(otp.Value))
		result, err := c.cfg.RealmRemover.ConfirmRealmRemoval(ctx, serverID, begin.OperationID, secret, begin.RecoveryKitPath)
		for i := range secret {
			secret[i] = 0
		}
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.n118", "Nie udało się dokończyć usuwania udziału"), c.actionErrorBody(err))
			return
		}
		info := "Udział FileES został usunięty."
		presentationKey := "result.realmRemovedEmpty"
		if result.ArchiveCount > 0 {
			presentationKey = "result.realmRemovedArchives"
			info += fmt.Sprintf("\n\nPakiet odzyskiwania zapisano w:\n%s\n\nArchiwa: %d. Pobieranie jest dostępne do %s; potem do %s pozostaje kontakt z administratorem.\n\nNastępne okno pozwoli pobrać dumpy. Później ta sama lista jest w menu FileES → Odzyskiwanie repozytoriów…", result.RecoveryKitPath, result.ArchiveCount, result.DownloadUntil, result.AdminGraceUntil)
		} else {
			info += "\n\nSerwer nie zachował archiwów repozytoriów (retencja wynosi 0 albo udział nie zawierał własnych repozytoriów). Nie utworzono akcji odzyskiwania."
		}
		if result.ErasureRequested {
			presentationKey += "Erasure"
			info += fmt.Sprintf("\n\nŻądanie usunięcia wszystkich danych zostało przyjęte. Proces może potrwać do %d dni; o zakończeniu zostaniesz poinformowany e-mailem.", result.ErasureMaxDays)
		}
		_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: presentationKey, PresentationArgs: map[string]string{"path": result.RecoveryKitPath, "count": strconv.Itoa(result.ArchiveCount), "downloadUntil": result.DownloadUntil, "adminUntil": result.AdminGraceUntil, "days": strconv.Itoa(result.ErasureMaxDays)}, Title: "Usuwanie udziału przyjęte", Text: info})
		if c.cfg.Refresh != nil {
			c.cfg.Refresh()
		}
		if result.ArchiveCount > 0 {
			c.startRecoveryDownload(ctx, begin.OperationID)
		}
	}()
}

func (c *Controller) settingsDialogRequest(vm app.ViewModel, serverID, repoID string) (platform.SettingsDialogRequest, bool) {
	request := platform.SettingsDialogRequest{Title: "Ustawienia FileES", TextKey: "view.settings", Text: "Wybierz serwer, potem działanie."}
	for _, server := range vm.Servers {
		if serverID != "" && server.ID != serverID {
			continue
		}
		pending := c.pendingAttachments(vm, server.ID)
		row, hadPending := settingsServerRow(vm, server, pending, c.cfg.QuarantineBrowser != nil, c.cfg.HistoryBrowser != nil)
		if hadPending {
			request.TextKey = "view.settingsPending"
			request.Text = "Wybierz serwer, potem działanie. Pierwszy checkout trwa w tle; wiersz „łączenie…” odświeży się po potwierdzeniu przez demona."
		}
		if serverID != "" {
			request.Title = "FileES — " + row.Name
			request.TextKey = "view.server"
			request.Text = "Wybierz działanie dla tego serwera."
			if hadPending {
				request.TextKey = "view.serverPending"
				request.Text += " Pierwszy checkout trwa w tle; wiersz „łączenie…” odświeży się po potwierdzeniu przez demona."
			}
		}
		if repoID != "" {
			var focused *platform.SettingsFolder
			for i := range row.Folders {
				if row.Folders[i].ID == repoID {
					folder := row.Folders[i]
					focused = &folder
					break
				}
			}
			if focused == nil {
				continue
			}
			row.Folders = []platform.SettingsFolder{*focused}
			request.FocusRepoID = repoID
			request.Title = "Folder — " + focused.Name
			request.TextKey = "view.folder"
			request.Text = "Działania dotyczą wyłącznie tego folderu."
		}
		request.Servers = append(request.Servers, row)
	}
	if repoID == "" {
		if rec, ok := recoverySettingsDialogRequest(vm); ok {
			request.Recoveries = rec.Recoveries
		}
	}
	if len(request.Servers) == 0 && len(request.Recoveries) == 0 {
		return platform.SettingsDialogRequest{}, false
	}
	return request, true
}

func settingsServerRow(vm app.ViewModel, server app.ServerViewModel, pending map[string]pendingAttachment, quarantineBrowser, historyBrowser bool) (platform.SettingsServer, bool) {
	name := server.DisplayName
	if strings.TrimSpace(name) == "" {
		name = server.ID
	}
	address := server.Address
	if address != "" {
		address = settingsServerHost(address)
	}
	realm := server.RealmAlias
	clientID := server.ClientID
	minutes := server.SessionTimeoutMin
	if minutes <= 0 {
		minutes = 30
	}
	row := platform.SettingsServer{ID: server.ID, Name: name, Address: address, Realm: realm, ClientID: clientID, CanSetRealmVisibility: vm.CanSetRealmVisibility() && strings.TrimSpace(server.RealmAlias) != "", CanSetRealmBranding: vm.CanSetRealmBranding() && strings.TrimSpace(server.RealmAlias) != "", CanClaimRealmAlias: server.NeedsRealmAliasClaim() && vm.CanClaimRealmAlias(), CanPairMobile: vm.Connected && !vm.Stale, CanSetSessionTimeout: vm.CanSetSessionTimeout(), SessionTimeoutMin: minutes, CanAddFolder: vm.Connected && !vm.Stale && server.CanOfferRepositoryCreation()}
	hadPending := false
	for _, repo := range server.Repos {
		repoName := repo.DisplayName
		if strings.TrimSpace(repoName) == "" {
			repoName = repo.ID
		}
		path := repo.LocalPath
		if path == "" {
			path = "brak lokalnego folderu"
		}
		state := settingsRepositoryState(repo)
		stateKey := settingsRepositoryState(repo, func(key, _ string) string { return key })
		pendingAttachment, connecting := pending[repo.ID]
		if connecting {
			path = pendingAttachment.localPath
			state = "łączenie…"
			stateKey = "repoState.connecting"
			hadPending = true
		}
		access := "tylko odczyt"
		accessKey := "access.r"
		if repo.Access == "rw" {
			access = "odczyt i zapis"
			accessKey = "access.rw"
		}
		attachmentRequired := repo.AttachmentPolicy == "required"
		ownedAndCreatable := server.Owns(repo) && server.CanOfferRepositoryCreation()
		locallyProvisioning := repo.LocallyProvisioning()
		lockRequired := repo.RequiresLock()
		// Shown on every client, not only the owner's: this is the sentence
		// that turns an unexplained read-only file into a stated rule.
		editing := "swobodna"
		editingKey := "repoState.freeEditing"
		if lockRequired {
			editing = "wymaga wypożyczenia"
			editingKey = "repoState.lockEditing"
		}
		canSetEditingPolicy := repo.Purpose == "" && !locallyProvisioning && vm.CanSetEditingPolicy() && server.Owns(repo) && repo.Attached
		var problem *platform.FolderProblem
		if found, ok := vm.FolderProblem(repo.ID); ok {
			// The owner's wording follows ownership, not whether the
			// action can run this moment: a stale projection told the owner
			// to ask the owner (2026-09-25). The button still needs the action.
			remedy := "ask_owner"
			if server.Owns(repo) && lockRequired {
				remedy = "disable_editing_lock"
			}
			problem = &platform.FolderProblem{Kind: found.Kind, Path: found.Path, Since: found.Since, Code: found.Code, Reason: found.Reason, Holder: found.Holder, HolderSince: found.HolderSince, More: found.More, Remedy: remedy}
		}
		conversionError, conversionRecovery := "", ""
		if repo.Conversion != nil {
			conversionError, conversionRecovery = repo.Conversion.Error, repo.Conversion.RecoveryPath
		}
		row.Folders = append(row.Folders, platform.SettingsFolder{
			Problem: problem,
			ID:      repo.ID, Name: repoName, LocalPath: path, State: state, Access: access,
			StateKey: stateKey, AccessKey: accessKey, EditingKey: editingKey,
			Editing:      editing,
			LockRequired: lockRequired,
			// Ownership alone, not ownedAndCreatable: whether a realm may
			// create new repositories says nothing about its right to set
			// the working rules of one it already owns.
			CanSetEditingPolicy:      canSetEditingPolicy,
			CanManageGrants:          repo.Purpose == "" && !locallyProvisioning && vm.CanManageRealmGrants() && ownedAndCreatable,
			CanManagePublicShares:    repo.Purpose == "" && !locallyProvisioning && vm.CanManagePublicShares() && ownedAndCreatable,
			CanManageUploadChannels:  repo.Purpose == "" && !locallyProvisioning && vm.CanManageUploadChannels() && ownedAndCreatable,
			CanReviewQuarantine:      quarantineBrowser && vm.CanReviewQuarantine() && server.Owns(repo) && repo.Purpose == "upload_trash",
			CanBrowseHistory:         historyBrowser && vm.CanBrowseHistory() && server.Owns(repo) && repo.Purpose == "",
			CanConnect:               repo.Purpose == "" && !connecting && !repo.Attached && repo.DisplayState() == app.RepoDisplayUnattached && vm.CanAttachRepository(),
			CanLocate:                repo.Attached && repo.DisplayState() == app.RepoDisplayAttention && repo.CurrentOp != nil && *repo.CurrentOp == "working_copy_missing" && vm.CanLocateRepository(),
			CanMove:                  vm.CanMoveRepository(repo),
			CanConvert:               conversionAllowed(vm, repo, "begin"),
			CanRetryConversion:       conversionAllowed(vm, repo, "retry"),
			CanRollbackConversion:    conversionAllowed(vm, repo, "rollback"),
			ConversionError:          conversionError,
			ConversionRecoveryPath:   conversionRecovery,
			CanExplorerShortcut:      repo.Purpose == "" && repo.ExplorerShortcut != nil && repo.Attached && !locallyProvisioning && vm.Connected && !vm.Stale && vm.CanExplorerShortcut(),
			CanDetach:                repo.Attached && !attachmentRequired && vm.CanDetachRepository(),
			CanDelete:                repo.Purpose == "" && !locallyProvisioning && !attachmentRequired && vm.CanDeleteRepository() && ownedAndCreatable,
			CanLoadDump:              repo.Purpose == "" && !locallyProvisioning && repo.Attached && ownedAndCreatable,
			CanRetryLifecycle:        vm.CanRepairRepositoryLifecycle() && repo.CanRetryLifecycle && repo.LifecycleOperationID != "",
			CanResolveIntents:        repo.Purpose == "" && vm.Connected && !vm.Stale && vm.CanResolveIntents() && repo.Attached && repo.Access == "rw" && repo.Pending.RenameUncertain > 0,
			CanResolveCommitRecovery: repo.Purpose == "" && vm.Connected && !vm.Stale && vm.CanResolveCommitRecovery() && repo.Attached && repo.Access == "rw" && repo.CommitRecoveryRequired,
			LastCommitAt:             repo.LastCommitAt,
			CanFoldInactive:          vm.CanFoldInactive(repo),
			CanAbandonLifecycle:      vm.CanRepairRepositoryLifecycle() && repo.CanAbandonLifecycle && repo.LifecycleOperationID != "",
		})
		if p := repo.Conversion; p != nil && p.OperationID != "" && p.Phase != "complete" && p.Phase != "canceled" && p.Phase != "rolled_back" {
			folder := &row.Folders[len(row.Folders)-1]
			folder.CanMove, folder.CanDetach, folder.CanDelete, folder.CanLoadDump = false, false, false, false
			folder.CanRetryLifecycle, folder.CanAbandonLifecycle, folder.CanLocate = false, false, false
		}
	}
	return row, hadPending
}

func (c *Controller) startRepairRepositoryLifecycle(ctx context.Context, serverID, repoID, strategy string) {
	key := "repair-lifecycle:" + serverID + ":" + repoID
	if serverID == "" || repoID == "" || c.cfg.RepositoryRepairer == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		repo, ok := findRepo(vm, repoID)
		if !ok || repo.ServerID != serverID || repo.LifecycleOperationID == "" || !vm.CanRepairRepositoryLifecycle() {
			return
		}
		allowed := (strategy == "retry" && repo.CanRetryLifecycle) || (strategy == "abandon" && repo.CanAbandonLifecycle)
		if !allowed {
			return
		}
		if strategy == "abandon" {
			if c.cfg.Prompter == nil {
				return
			}
			name := firstNonBlank(repo.DisplayName, repo.ID)
			confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "confirm.abandonLocal", PresentationArgs: map[string]string{"name": name, "path": repo.LocalPath},
				Title:       "Zakończ starą próbę lokalną",
				Text:        name + "\n" + repo.LocalPath + "\n\nFileES zachowa wszystkie pliki i nie zmieni repozytorium na serwerze. Kopia robocza może zostać ponownie przyjęta tylko po potwierdzeniu jej tożsamości i dostępności danych. Folder z niepobranymi plikami innego programu pozostanie odłączony, a repozytorium będzie widoczne jako zdalne. Ponowne podłączenie wymaga stanu i uprawnień, które na to pozwalają.",
				ConfirmText: "Zakończ próbę", CancelText: "Anuluj",
			})
			if err != nil || !confirmed {
				return
			}
		}
		latest := c.cfg.ViewModel()
		current, currentOK := findRepo(latest, repoID)
		if !currentOK || current.ServerID != serverID || current.LifecycleOperationID != repo.LifecycleOperationID || !latest.CanRepairRepositoryLifecycle() {
			return
		}
		if (strategy == "retry" && !current.CanRetryLifecycle) || (strategy == "abandon" && !current.CanAbandonLifecycle) {
			return
		}
		repo = current
		label := c.uiText("pending.retry", "Ponawianie działania")
		if strategy == "abandon" {
			label = c.uiText("pending.abandon", "Kończenie starej próby")
		}
		state, err := c.cfg.RepositoryRepairer.RepairRepositoryLifecycle(ctx, repo.LifecycleOperationID, serverID, repoID, strategy)
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.n119", "Nie udało się naprawić lokalnego stanu folderu"), c.actionErrorBody(err))
			return
		}
		// The daemon has now durably accepted the repair and replaced the old
		// error projection with an in-progress operation fence. Starting the
		// presentation barrier here prevents an unchanged pre-request snapshot
		// from being mistaken for a new asynchronous failure.
		actionID := c.startProjectedAction(app.PendingAction{
			Kind: "repair_repository_lifecycle", ServerID: serverID, RepoID: repoID, Label: label,
			ExpectedLifecycleOperationID: repo.LifecycleOperationID,
		})
		c.awaitProjectedAction(actionID)
		title := c.uiText("feedback.retry", "Ponowienie działania uruchomione")
		body := firstNonBlank(repo.DisplayName, repo.ID)
		if strategy == "abandon" {
			title = c.uiText("feedback.abandoned", "Stara próba lokalna zakończona")
			if state == "attached" {
				body += c.uiText("feedback.adopted", " — istniejąca kopia robocza została ponownie przyjęta")
			} else {
				body += c.uiText("feedback.chooseAgain", " — folder nie jest podłączony; repozytorium pozostaje na serwerze")
			}
		}
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: title, Body: body, Urgency: platform.UrgencyNormal})
		if actionID == "" && c.cfg.Refresh != nil {
			c.cfg.Refresh()
		}
	}()
}

func (c *Controller) startLocateRepository(ctx context.Context, serverID, repoID string) {
	key := "locate-repository:" + serverID + ":" + repoID
	if serverID == "" || repoID == "" || c.cfg.RepositoryLocator == nil || c.cfg.FolderPicker == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		repo, ok := locatableRepository(c.cfg.ViewModel(), serverID, repoID)
		if !ok {
			return
		}
		name := strings.TrimSpace(repo.DisplayName)
		if name == "" {
			name = repo.ID
		}
		picked, err := c.cfg.FolderPicker.PickFolder(ctx, platform.PickFolderRequest{Title: fmt.Sprintf(c.uiText("picker.moved", "Wskaż przeniesioną kopię roboczą repozytorium „%s”"), name)})
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.n120", "Nie można wskazać kopii roboczej"), name+" — "+c.actionErrorBody(err))
			return
		}
		if picked.Cancelled {
			return
		}
		if !filepath.IsAbs(picked.Path) {
			c.reportActionError(ctx, key, c.uiText("feedback.n120", "Nie można wskazać kopii roboczej"), name+" — wybrana ścieżka nie jest bezwzględna")
			return
		}
		operationID, err := c.cfg.RepositoryLocator.LocateRepository(ctx, serverID, repoID, filepath.Clean(picked.Path))
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.n121", "Nie można połączyć przeniesionej kopii"), name+" — "+c.actionErrorBody(err))
			return
		}
		c.awaitLocateOutcome(ctx, key, name, operationID)
	}()
}

func (c *Controller) startMoveRepository(ctx context.Context, serverID, repoID string) {
	key := "move-repository:" + serverID + ":" + repoID
	if serverID == "" || repoID == "" || c.cfg.RepositoryRelocator == nil || c.cfg.FolderPicker == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		repo, ok := findRepo(vm, repoID)
		if !ok || repo.ServerID != serverID || !vm.CanMoveRepository(repo) {
			return
		}
		name := firstNonBlank(repo.DisplayName, repo.ID)
		picked, err := c.cfg.FolderPicker.PickFolder(ctx, platform.PickFolderRequest{Title: fmt.Sprintf(c.uiText("picker.moveParent", "Wybierz folder nadrzędny (nie folder „%s”)"), name), InitialDir: filepath.Dir(repo.LocalPath)})
		if err != nil || picked.Cancelled {
			if err != nil {
				c.reportActionError(ctx, key, c.uiText("feedback.moveFailed", "Nie udało się przenieść folderu"), c.actionErrorBody(err))
			}
			return
		}
		pickedPath := filepath.Clean(picked.Path)
		base := filepath.Base(filepath.Clean(repo.LocalPath))
		if strings.EqualFold(pickedPath, filepath.Clean(repo.LocalPath)) {
			c.reportActionError(ctx, key, c.uiText("feedback.moveFailed", "Nie udało się przenieść folderu"), fmt.Sprintf(c.uiText("feedback.moveSelectParent", "Wskaż folder nadrzędny, np. „%s”, a nie przygotowany folder „%s”. FileES sam przeniesie do niego cały folder."), filepath.Dir(pickedPath), base))
			return
		}
		folderName, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.localFolderName", Title: "Nazwa lokalnego folderu", Text: "Zachowaj obecną nazwę albo wpisz nową. Nazwa repozytorium na serwerze pozostanie bez zmian.", Label: "Nazwa folderu", Default: base})
		if err != nil || folderName.Cancelled {
			if err != nil {
				c.reportActionError(ctx, key, c.uiText("feedback.moveFailed", "Nie udało się przenieść folderu"), c.actionErrorBody(err))
			}
			return
		}
		if portablepath.SegmentProblem(folderName.Value) != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.moveFailed", "Nie udało się przenieść folderu"), c.uiText("feedback.localFolderNameInvalid", "Wpisz pojedynczą nazwę folderu bez znaków niedozwolonych przez system."))
			return
		}
		target := filepath.Join(pickedPath, folderName.Value)
		if !filepath.IsAbs(target) || filepath.Clean(target) == filepath.Clean(repo.LocalPath) {
			c.reportActionError(ctx, key, c.uiText("feedback.moveFailed", "Nie udało się przenieść folderu"), c.uiText("feedback.moveSame", "Wybierz inny folder nadrzędny lub zmień lokalną nazwę."))
			return
		}
		confirmation := platform.ConfirmRequest{PresentationKey: "confirm.moveFolder", PresentationArgs: map[string]string{"name": name, "source": repo.LocalPath, "target": target}, Title: "Przenieś folder FileES", Text: "FileES zatrzyma synchronizację, przeniesie cały folder wraz z lokalnymi zmianami i wznowi pracę w nowej lokalizacji.", ConfirmText: "Przenieś", CancelText: "Anuluj"}
		preserveRecovery := vm.MovePreservesRecovery(repo)
		if preserveRecovery {
			confirmation.PresentationKey = "confirm.moveFolderRecovery"
			confirmation.Title = "Przenieś folder ze stanem odzyskiwania"
			confirmation.Text = "FileES przeniesie cały folder i zachowa stan niezakończonej operacji SVN. Odzyskiwanie będzie kontynuowane na nowym dysku. To nie usuwa błędów ani nie ponawia niepewnej publikacji."
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, confirmation)
		if err != nil || !confirmed {
			return
		}
		var operationID string
		if preserveRecovery {
			relocator, ok := c.cfg.RepositoryRelocator.(RecoveryRepositoryRelocator)
			if !ok {
				return
			}
			operationID, err = relocator.RelocateRecoveryRepository(ctx, serverID, repoID, target)
		} else {
			operationID, err = c.cfg.RepositoryRelocator.RelocateRepository(ctx, serverID, repoID, target)
		}
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.moveFailed", "Nie udało się przenieść folderu"), name+" — "+c.actionErrorBody(err))
			return
		}
		c.awaitRelocationOutcome(ctx, key, name, target, operationID)
	}()
}

func (c *Controller) awaitRelocationOutcome(ctx context.Context, key, name, target, operationID string) {
	interval, timeout := c.cfg.CreationStatusPollInterval, c.cfg.CreationStatusPollTimeout
	if interval <= 0 {
		interval = creationStatusPollInterval
	}
	if timeout <= 0 {
		timeout = creationStatusPollTimeout
	}
	deadline := time.Now().Add(timeout)
	queued := false
	for time.Now().Before(deadline) {
		state, lastError, err := c.cfg.RepositoryRelocator.RelocationStatus(ctx, operationID)
		if err == nil && state == "relocation_queued" && !queued {
			queued = true
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.moveQueued", "Przeniesienie czeka w kolejce"), Body: name + "\n" + target + "\n" + c.uiText("feedback.moveQueuedBody", "FileES wykona je automatycznie po zwolnieniu blokady. Nie musisz ponawiać żądania."), Urgency: platform.UrgencyNormal})
		}
		if err == nil && state == "attached" && lastError == "" {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.moveComplete", "Folder przeniesiony"), Body: name + "\n" + target, Urgency: platform.UrgencyNormal})
			if c.cfg.Refresh != nil {
				c.cfg.Refresh()
			}
			return
		}
		if err == nil && lastError != "" {
			body := name + " — " + lastError
			if moveBlockedByOpenHandle(lastError) {
				body += "\n\n" + c.uiText("feedback.moveClosePrograms", "Zamknij programy i okna Eksploratora, które mogą pracować z zawartością tej kopii roboczej, a następnie spróbuj ponownie.")
			}
			c.reportActionError(ctx, key, c.uiText("feedback.moveFailed", "Nie udało się przenieść folderu"), body)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
	c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.movePending", "Przenoszenie folderu nie zostało jeszcze potwierdzone"), Body: name + "\n" + target, Urgency: platform.UrgencyNormal})
}

func moveBlockedByOpenHandle(message string) bool {
	normalized := strings.ToLower(strings.TrimSpace(message))
	return strings.Contains(normalized, "access is denied") ||
		strings.Contains(normalized, "sharing violation") ||
		strings.Contains(normalized, "being used by another process")
}

func locatableRepository(vm app.ViewModel, serverID, repoID string) (app.RepoViewModel, bool) {
	if !vm.CanLocateRepository() {
		return app.RepoViewModel{}, false
	}
	for _, server := range vm.Servers {
		if server.ID != serverID {
			continue
		}
		for _, repo := range server.Repos {
			if repo.ID == repoID && repo.Attached && repo.DisplayState() == app.RepoDisplayAttention && repo.CurrentOp != nil && *repo.CurrentOp == "working_copy_missing" {
				return repo, true
			}
		}
	}
	return app.RepoViewModel{}, false
}

func (c *Controller) awaitLocateOutcome(ctx context.Context, key, name, operationID string) {
	interval, timeout := c.cfg.CreationStatusPollInterval, c.cfg.CreationStatusPollTimeout
	if interval <= 0 {
		interval = creationStatusPollInterval
	}
	if timeout <= 0 {
		timeout = creationStatusPollTimeout
	}
	deadline := time.Now().Add(timeout)
	delay := interval
	var lastStatusError error
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			body := name + c.uiText("feedback.notConfirmed", " — FileES nie potwierdził wskazanej kopii")
			if lastStatusError != nil {
				body += ": " + lastStatusError.Error()
			}
			c.reportActionError(ctx, key, c.uiText("feedback.n121", "Nie można połączyć przeniesionej kopii"), body)
			return
		}
		if delay > remaining {
			delay = remaining
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-timer.C:
		}
		state, lastErrorKey, lastError, err := c.cfg.RepositoryLocator.LocateStatus(ctx, operationID)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			lastStatusError = err
			delay *= 2
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			continue
		}
		lastStatusError = nil
		delay = interval
		switch state {
		case "error":
			c.reportActionError(ctx, key, c.uiText("feedback.n121", "Nie można połączyć przeniesionej kopii"), name+" — "+c.locateErrorBody(lastErrorKey, lastError))
			return
		case "attached":
			if strings.TrimSpace(lastError) != "" {
				c.reportActionError(ctx, key, c.uiText("feedback.n121", "Nie można połączyć przeniesionej kopii"), name+" — "+c.locateErrorBody(lastErrorKey, lastError))
				return
			}
			title := c.uiText("feedback.locatedTitle", "Kopia robocza została wskazana")
			body := name + c.uiText("feedback.locatedBody", " — FileES używa teraz wybranego folderu.")
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: title, Body: body, Urgency: platform.UrgencyNormal})
			if c.cfg.Prompter != nil {
				_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "result.located", PresentationArgs: map[string]string{"name": name}, Title: title, Text: body})
			}
			if c.cfg.Refresh != nil {
				c.cfg.Refresh()
			}
			return
		}
	}
}

func (c *Controller) startConnectRepositories(ctx context.Context, serverID string, repoIDs []string, reopenSettings bool) {
	key := "connect-repositories:" + serverID
	if serverID == "" || len(repoIDs) == 0 || c.cfg.RepositoryAttacher == nil || c.cfg.FolderPicker == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		defer func() {
			if ctx.Err() == nil {
				if c.cfg.Refresh != nil {
					c.cfg.Refresh()
				}
				if reopenSettings {
					c.startSettings(ctx, serverID, "")
				}
			}
		}()

		seen := make(map[string]bool, len(repoIDs))
		for _, repoID := range repoIDs {
			repoID = strings.TrimSpace(repoID)
			if repoID == "" || seen[repoID] {
				continue
			}
			seen[repoID] = true
			vm := c.cfg.ViewModel()
			repo, ok := attachableRepository(vm, serverID, repoID)
			if !ok {
				continue
			}
			name := repo.DisplayName
			if strings.TrimSpace(name) == "" {
				name = repo.ID
			}
			picked, err := c.cfg.FolderPicker.PickFolder(ctx, platform.PickFolderRequest{Title: fmt.Sprintf(c.uiText("picker.attach", "Wybierz lub utwórz lokalny folder dla repozytorium „%s”"), name)})
			if err != nil {
				c.reportActionError(ctx, key, c.uiText("feedback.n122", "Nie można wybrać lokalnego folderu"), name+" — "+err.Error())
				return
			}
			if picked.Cancelled {
				return
			}
			if strings.TrimSpace(picked.Path) == "" || !filepath.IsAbs(picked.Path) {
				c.reportActionError(ctx, key, c.uiText("feedback.n123", "Nie można połączyć repozytorium"), name+" — wybrana ścieżka nie jest bezwzględna")
				return
			}
			if _, ok := attachableRepository(c.cfg.ViewModel(), serverID, repoID); !ok {
				continue
			}
			actionID := c.startProjectedAction(app.PendingAction{
				Kind: string(platform.SettingsDialogConnectRepos), ServerID: serverID, RepoID: repoID,
				Label: c.uiText("pending.attach", "Łączenie folderu"), ExpectedRepoAttached: true,
			})
			operationID, err := c.cfg.RepositoryAttacher.AttachRepository(ctx, serverID, repoID, filepath.Clean(picked.Path))
			if err != nil {
				c.finishProjectedAction(actionID)
				_, body, _ := c.operationErrorPresentation("połączenie repozytorium", err)
				c.reportActionError(ctx, key, c.uiText("feedback.n123", "Nie można połączyć repozytorium"), name+" — "+body)
				continue
			}
			c.setPendingAttachment(serverID, repoID, filepath.Clean(picked.Path), operationID)
			c.awaitProjectedAction(actionID)
			c.notify(ctx, platform.Notification{ID: "repository-attach." + repoID, Group: "repository-attach." + repoID, Title: c.uiText("feedback.n004", "Rozpoczęto pierwszy checkout"), Body: name + " — " + filepath.Clean(picked.Path), Urgency: platform.UrgencyNormal})
			c.tasks.Add(1)
			go func(serverID, repoID, name, operationID, actionID, localPath string) {
				defer c.tasks.Done()
				defer c.showProgressKey(ctx, "progress.attach", map[string]string{"name": name, "path": localPath}, "Pierwszy checkout", name+" — trwa pobieranie…")()
				if !c.awaitAttachmentOutcome(ctx, serverID, repoID, name, operationID) {
					c.finishProjectedAction(actionID)
				}
				c.awaitRepositorySettled(ctx, localPath)
			}(serverID, repoID, name, operationID, actionID, filepath.Clean(picked.Path))
		}
	}()
}

// startCreateAnchor makes a folder the Explorer anchor of a repository
// without a copy on this computer (owner, 2026-09-28). The user picks where;
// the anchor is a new folder named after the repository inside it, because an
// anchor can only be made in a new or empty folder. Validation (not empty,
// inside another working copy, under another sync provider) is the daemon's
// and comes back as a readable message.
func (c *Controller) startCreateAnchor(ctx context.Context, serverID, repoID string) {
	key := "create-anchor:" + serverID + ":" + repoID
	creator, ok := c.cfg.RepositoryAttacher.(RepositoryAnchorCreator)
	if serverID == "" || repoID == "" || !ok || c.cfg.FolderPicker == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		repo, ok := attachableRepository(c.cfg.ViewModel(), serverID, repoID)
		if !ok {
			return
		}
		name := repo.DisplayName
		if strings.TrimSpace(name) == "" {
			name = repo.ID
		}
		picked, err := c.cfg.FolderPicker.PickFolder(ctx, platform.PickFolderRequest{Title: fmt.Sprintf(c.uiText("picker.anchor", "Wybierz folder, w którym powstanie punkt zaczepienia „%s”"), name)})
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.anchorFailed", "Nie można utworzyć punktu zaczepienia"), name+" — "+err.Error())
			return
		}
		if picked.Cancelled {
			return
		}
		if strings.TrimSpace(picked.Path) == "" || !filepath.IsAbs(picked.Path) {
			c.reportActionError(ctx, key, c.uiText("feedback.anchorFailed", "Nie można utworzyć punktu zaczepienia"), name+" — wybrana ścieżka nie jest bezwzględna")
			return
		}
		if _, ok := attachableRepository(c.cfg.ViewModel(), serverID, repoID); !ok {
			return
		}
		localPath := filepath.Join(filepath.Clean(picked.Path), anchorFolderName(name, repo.ID))
		defer c.showProgressKey(ctx, "progress.anchor", map[string]string{"name": name, "path": localPath}, "Tworzenie punktu zaczepienia", name+" — oczekuję na wolny termin i przygotowuję folder wirtualny…")()
		actionID := c.startProjectedAction(app.PendingAction{
			Kind: string(tray.IntentCreateAnchor), ServerID: serverID, RepoID: repoID,
			Label: c.uiText("pending.anchor", "Tworzenie punktu zaczepienia"), ExpectedRepoAttached: true,
		})
		operationID, err := c.createAnchorWhenReady(ctx, creator, serverID, repoID, localPath)
		if err != nil {
			c.finishProjectedAction(actionID)
			c.reportActionError(ctx, key, c.uiText("feedback.anchorFailed", "Nie można utworzyć punktu zaczepienia"), name+" — "+c.actionErrorBody(err))
			return
		}
		c.setPendingAttachment(serverID, repoID, localPath, operationID)
		if !c.awaitAttachmentOutcome(ctx, serverID, repoID, name, operationID) {
			c.finishProjectedAction(actionID)
			return
		}
		c.awaitProjectedAction(actionID)
		c.notify(ctx, platform.Notification{ID: "repository-anchor." + repoID, Group: "repository-anchor." + repoID, Title: c.uiText("feedback.anchorCreated", "Utworzono punkt zaczepienia w Eksploratorze"), Body: name + " — " + localPath, Urgency: platform.UrgencyNormal})
	}()
}

// anchorFolderName keeps a repository name usable as one folder on Windows:
// no separators or reserved characters, no trailing dots or spaces.
func anchorFolderName(name, fallback string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, strings.TrimSpace(name))
	cleaned = strings.TrimRight(cleaned, ". ")
	if cleaned == "" || cleaned == "_" {
		return fallback
	}
	return cleaned
}

func pendingAttachmentKey(serverID, repoID string) string {
	return serverID + "\x00" + repoID
}

func (c *Controller) setPendingAttachment(serverID, repoID, localPath, operationID string) {
	c.pendingMu.Lock()
	c.pending[pendingAttachmentKey(serverID, repoID)] = pendingAttachment{localPath: localPath, operationID: operationID}
	c.pendingMu.Unlock()
}

func (c *Controller) clearPendingAttachment(serverID, repoID, operationID string) {
	key := pendingAttachmentKey(serverID, repoID)
	c.pendingMu.Lock()
	if pending, ok := c.pending[key]; ok && (operationID == "" || pending.operationID == operationID) {
		delete(c.pending, key)
	}
	c.pendingMu.Unlock()
}

// pendingAttachments returns the controller-owned optimistic overlay for the
// settings snapshot. Lifecycle "attached" can precede the next daemon model
// tick, so success polling deliberately does not clear it. The overlay is
// removed only when the authoritative ViewModel finally reports Attached.
func (c *Controller) pendingAttachments(vm app.ViewModel, serverID string) map[string]pendingAttachment {
	attached := make(map[string]bool)
	for _, server := range vm.Servers {
		if server.ID != serverID {
			continue
		}
		for _, repo := range server.Repos {
			attached[repo.ID] = repo.Attached
		}
	}

	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	result := make(map[string]pendingAttachment)
	prefix := serverID + "\x00"
	for key, pending := range c.pending {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		repoID := strings.TrimPrefix(key, prefix)
		if attached[repoID] {
			delete(c.pending, key)
			continue
		}
		result[repoID] = pending
	}
	return result
}

func attachableRepository(vm app.ViewModel, serverID, repoID string) (app.RepoViewModel, bool) {
	if !vm.CanAttachRepository() {
		return app.RepoViewModel{}, false
	}
	for _, server := range vm.Servers {
		if server.ID != serverID {
			continue
		}
		for _, repo := range server.Repos {
			if repo.ID == repoID && repo.Purpose == "" && !repo.Attached && repo.DisplayState() == app.RepoDisplayUnattached {
				return repo, true
			}
		}
	}
	return app.RepoViewModel{}, false
}

// settingsServerHost keeps the management table readable. The transport port
// remains available in technical server information, but is not part of the
// user-facing server label. It also avoids duplicating a port that is already
// present in older profile addresses.
func settingsServerHost(address string) string {
	address = strings.TrimSpace(address)
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	if colon := strings.LastIndex(address, ":"); colon > 0 && strings.Count(address, ":") == 1 {
		if _, err := strconv.ParseUint(address[colon+1:], 10, 16); err == nil {
			return address[:colon]
		}
	}
	return address
}

func recoverySettingsDialogRequest(vm app.ViewModel) (platform.SettingsDialogRequest, bool) {
	if len(vm.Recoveries) == 0 {
		return platform.SettingsDialogRequest{}, false
	}
	request := platform.SettingsDialogRequest{Title: "Odzyskiwanie repozytoriów FileES", TextKey: "view.recovery", Text: "Dostępne archiwa odzyskiwania."}
	for _, recovery := range vm.Recoveries {
		status := "Pobierz archiwa repozytoriów do " + recovery.DownloadUntil
		if !recovery.CanDownload {
			contact := recovery.AdminContact
			if contact == "" {
				contact = "administrator serwera"
			}
			status = "Odzyskiwanie repozytoriów: " + contact + " do " + recovery.AdminGraceUntil
		}
		request.Recoveries = append(request.Recoveries, platform.SettingsRecovery{
			OperationID: recovery.OperationID, ServerName: recovery.ServerName, KitPath: recovery.KitPath,
			Status: status, CanDownload: recovery.CanDownload,
		})
	}
	return request, true
}

func settingsRepositoryState(repo app.RepoViewModel, texts ...func(string, string) string) string {
	text := fallbackText
	if len(texts) > 0 && texts[0] != nil {
		text = texts[0]
	}
	if !repo.Attached {
		if strings.TrimSpace(repo.LocalPath) != "" {
			switch repo.DisplayState() {
			case app.RepoDisplayInitializing, app.RepoDisplayBaselining, app.RepoDisplayBusy:
				return text("repoState.importing", "import początkowy w toku")
			case app.RepoDisplayAttention:
				return text("repoState.importAttention", "import początkowy wymaga uwagi")
			case app.RepoDisplayOffline:
				return text("repoState.importOffline", "import początkowy — offline")
			default:
				return text("repoState.awaiting", "lokalny folder oczekuje na aktywację")
			}
		}
		return text("repoState.remote", "nieprzypięte lokalnie")
	}
	switch repo.DisplayState() {
	case app.RepoDisplayActive:
		return text("repoState.active", "aktywne")
	case app.RepoDisplayBusy, app.RepoDisplayInitializing, app.RepoDisplayBaselining:
		return text("repoState.busy", "praca w toku")
	case app.RepoDisplayPaused:
		return text("repoState.paused", "wstrzymane")
	case app.RepoDisplayStopping:
		return text("repoState.stopping", "zatrzymywanie")
	case app.RepoDisplayOffline:
		return text("repoState.offline", "offline")
	case app.RepoDisplayAttention:
		return text("repoState.attention", "wymaga uwagi")
	case app.RepoDisplayDisabled:
		return text("repoState.disabled", "wyłączone")
	case app.RepoDisplayRevoked:
		return text("repoState.revoked", "dostęp cofnięty")
	default:
		return text("repoState.unknown", "stan nieznany")
	}
}

func (c *Controller) startDetachServer(ctx context.Context, serverID string) {
	key := "detach-server:" + serverID
	if serverID == "" || c.cfg.ServerDetacher == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		if !vm.CanDetachServer() {
			return
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.detachServer", Title: "Odłącz serwer od FileES", Text: "Wszystkie lokalne foldery tego serwera zostaną odłączone; pliki pozostaną na dysku. Serwer unieważni klucz tej instalacji, a lokalny profil z credentialami zostanie usunięty.", ConfirmText: "Odłącz serwer", CancelText: "Anuluj"})
		if err != nil || !confirmed {
			return
		}
		// A server that does not answer is only known to be gone when the
		// connection times out; until then the wait must look like work, not
		// like a frozen window, and the owner may send it to the background.
		name := serverDisplayName(vm, serverID)
		closeProgress := c.showProgressKey(ctx, "progress.detachServer", map[string]string{"name": name}, "Odłączanie serwera", "„"+name+"” — czekam na potwierdzenie serwera. Gdy serwer nie odpowiada, potrwa to do upływu limitu czasu; FileES pracuje dalej także w tle.")
		err = c.cfg.ServerDetacher.DetachServer(ctx, serverID)
		closeProgress()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if c.offerForceDropServer(ctx, serverID, err) {
				return
			}
			c.reportActionError(ctx, "server-detach."+serverID, c.uiText("feedback.n005", "Nie udało się odłączyć serwera"), c.actionErrorBody(err))
			return
		}
		c.notify(ctx, platform.Notification{ID: "server-detach." + serverID, Group: "server-detach." + serverID, Title: c.uiText("feedback.n006", "Serwer odłączony od FileES"), Body: c.uiText("feedback.n007", "Lokalne dane pozostały na dysku"), Urgency: platform.UrgencyNormal})
		if c.cfg.Refresh != nil {
			c.cfg.Refresh()
		}
	}()
}

// offerForceDropServer is the way out when a server cannot confirm its own
// detachment: unreachable, gone, or holding a folder record that the ordinary
// path refuses. It reports whether it took over the outcome; false leaves the
// original failure to the caller. Declining is an answer, not a failure.
func (c *Controller) offerForceDropServer(ctx context.Context, serverID string, cause error) bool {
	dropper, ok := c.cfg.ServerDetacher.(ServerForceDropper)
	if !ok || !c.cfg.ViewModel().CanForceDropServer() {
		return false
	}
	reason := c.actionErrorBody(cause)
	confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{
		PresentationKey: "dialog.forceDropServer", PresentationArgs: map[string]string{"reason": reason},
		Title:       "Serwer nie potwierdził odłączenia",
		Text:        "Powód: " + reason + "\n\nMożesz usunąć ten serwer tylko z tego komputera. Lokalne foldery zostaną odłączone, a pliki pozostaną na dysku. Klucz tej instalacji pozostanie ważny na serwerze, dopóki nie odwoła go administrator.",
		ConfirmText: "Usuń z tego komputera", CancelText: "Anuluj",
	})
	if err != nil || !confirmed {
		return true
	}
	name := serverDisplayName(c.cfg.ViewModel(), serverID)
	closeProgress := c.showProgressKey(ctx, "progress.forceDropServer", map[string]string{"name": name}, "Usuwanie serwera z tego komputera", "„"+name+"” — odłączam lokalne foldery; pliki zostają na dysku.")
	err = dropper.ForceDropServer(ctx, serverID)
	closeProgress()
	if err != nil {
		if ctx.Err() == nil {
			c.reportActionError(ctx, "server-detach."+serverID, c.uiText("feedback.n134", "Nie udało się usunąć serwera z tego komputera"), c.actionErrorBody(err))
		}
		return true
	}
	c.notify(ctx, platform.Notification{ID: "server-detach." + serverID, Group: "server-detach." + serverID, Title: c.uiText("feedback.n135", "Serwer usunięty z tego komputera"), Body: c.uiText("feedback.n136", "Lokalne dane pozostały na dysku; klucz na serwerze nie został odwołany"), Urgency: platform.UrgencyNormal})
	if c.cfg.Refresh != nil {
		c.cfg.Refresh()
	}
	return true
}

// serverDisplayName is the name the owner gave the server, or its ID.
func serverDisplayName(vm app.ViewModel, serverID string) string {
	for _, server := range vm.Servers {
		if server.ID == serverID && strings.TrimSpace(server.DisplayName) != "" {
			return server.DisplayName
		}
	}
	return serverID
}

func (c *Controller) startDetachRepository(ctx context.Context, serverID, repoID string, deleteRepository bool) {
	c.startDetachRepositoryMode(ctx, serverID, repoID, deleteRepository, false, "")
}

func (c *Controller) startDetachRepositoryMode(ctx context.Context, serverID, repoID string, deleteRepository, keepOnly bool, expectedPath string) {
	key := "detach:" + serverID + ":" + repoID
	if serverID == "" || repoID == "" || c.cfg.RepositoryDetacher == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		repo, ok := findRepo(vm, repoID)
		orphan := repo.ServerDeleted && repo.LocalCopyPreserved
		if !ok || repo.ServerID != serverID || (!deleteRepository && !repo.Attached && !vm.CanDetachDeletedCopy(repo)) || (deleteRepository && orphan) || !vm.Connected || vm.Stale {
			return
		}
		if keepOnly && (repo.Sparse || repo.Purpose != "" || repo.LocalPath != expectedPath) {
			return
		}
		name := repo.DisplayName
		if strings.TrimSpace(name) == "" {
			name = repo.ID
		}
		deleteLocal := false
		if !deleteRepository && !orphan {
			if repo.AttachmentPolicy == "required" || !vm.CanDetachRepository() {
				return
			}
			var chosen bool
			if keepOnly {
				chosen = c.confirmExplorerDetach(ctx, name, repo.LocalPath)
			} else {
				deleteLocal, chosen = c.chooseDetachMode(ctx, name, repo.LocalPath)
			}
			if !chosen {
				return
			}
		} else if !deleteRepository {
			if repo.AttachmentPolicy == "required" || !vm.CanDetachRepository() {
				return
			}
			title := "Odłącz folder od FileES"
			presentationKey := "confirm.detachFolder"
			text := fmt.Sprintf("%s\n%s\n\nSynchronizacja tego folderu zostanie zatrzymana. Pliki użytkownika pozostaną na dysku. Niewysłane dane pozostaną wyłącznie lokalnie. Metadane .svn i .filees oraz ikona FileES zostaną usunięte.\n\nJeśli to punkt zaczepienia w Eksploratorze, zachowane zostaną tylko pliki już pobrane. Niepobrane pozycje znikną z lokalnego folderu. Niczego nie pobierzemy ani nie usuniemy z serwera.", name, repo.LocalPath)
			if orphan {
				presentationKey = "confirm.detachOrphan"
				title = "Odłącz lokalną projekcję"
				text = fmt.Sprintf("%s\n%s\n\nRepozytorium zostało już usunięte na serwerze. Sprzątanie .svn i .filees zostało zakończone. Wpis i jego ostrzeżenie znikną z tego klienta. Folder oraz wszystkie zachowane pliki pozostaną na dysku, również niewysłana zawartość. Nie zostanie wykonana żadna operacja na serwerze.", name, repo.LocalPath)
			}
			confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{
				PresentationKey: presentationKey, PresentationArgs: map[string]string{"name": name, "path": repo.LocalPath},
				Title:       title,
				Text:        text,
				ConfirmText: "Odłącz folder", CancelText: "Anuluj",
			})
			if err != nil || !confirmed {
				return
			}
		} else {
			if repo.Purpose != "" || repo.AttachmentPolicy == "required" || !vm.CanDeleteRepository() || !repositoryOwnedByCurrentRealm(vm, repo) {
				return
			}
			location := "Repozytorium zostanie usunięte z serwera. Nie ma przypiętego lokalnego folderu. Historia serwerowa przestanie być dostępna."
			presentationKey := "confirm.deleteRemote"
			if repo.Attached {
				presentationKey = "confirm.deleteAttached"
				location = fmt.Sprintf("Repozytorium zostanie usunięte z serwera, a folder lokalny odłączony. Dane lokalne w %s pozostaną, ale synchronizacja i historia serwerowa przestaną być dostępne.", repo.LocalPath)
			}
			first, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{
				PresentationKey: presentationKey, PresentationArgs: map[string]string{"name": name, "path": repo.LocalPath},
				Title:       "Usuń repozytorium",
				Text:        name + "\n\n" + location,
				ConfirmText: "Przejdź dalej", CancelText: "Anuluj",
			})
			if err != nil || !first {
				return
			}
			second, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "confirm.deleteFinal", PresentationArgs: map[string]string{"name": name},
				Title:       "Ostateczne potwierdzenie",
				Text:        "To jest operacja destrukcyjna. Serwer zastosuje skonfigurowaną retencję; w trybie panic (retencja 0 dni) nie pozostanie żadna kopia do odzyskania.\n\nCzy na pewno trwale usunąć repozytorium „" + name + "”?",
				ConfirmText: "Usuń repozytorium", CancelText: "Nie usuwaj",
			})
			if err != nil || !second {
				return
			}
		}
		latest := c.cfg.ViewModel()
		current, ok := findRepo(latest, repoID)
		if !ok || current.ServerID != serverID || (!deleteRepository && !current.Attached && !latest.CanDetachDeletedCopy(current)) || !latest.Connected || latest.Stale {
			return
		}
		if orphan != (current.ServerDeleted && current.LocalCopyPreserved) || current.LocalPath != repo.LocalPath {
			return
		}
		if keepOnly && (current.Sparse || current.Purpose != "" || current.LocalPath != expectedPath) {
			return
		}
		if deleteRepository {
			if current.Purpose != "" || current.AttachmentPolicy == "required" || !latest.CanDeleteRepository() || !repositoryOwnedByCurrentRealm(latest, current) {
				return
			}
		} else if !latest.CanDetachRepository() || current.AttachmentPolicy == "required" {
			return
		}
		kind := string(tray.IntentDetachRepository)
		label := c.uiText("pending.detach", "Odłączanie folderu")
		if deleteRepository {
			kind = string(tray.IntentDeleteRepository)
			label = c.uiText("pending.delete", "Usuwanie repozytorium")
		}
		actionID := c.startProjectedAction(app.PendingAction{
			Kind: kind, ServerID: serverID, RepoID: repoID, Label: label,
			ExpectedRepoDetached: !deleteRepository && !orphan, ExpectedRepoDeleted: deleteRepository,
			ExpectedLocalProjectionDismissed: orphan,
		})
		var err error
		if deleteLocal {
			var cancelled bool
			cancelled, err = c.detachDeletingLocal(ctx, serverID, repoID, name)
			if cancelled {
				c.finishProjectedAction(actionID)
				return
			}
		} else {
			err = c.cfg.RepositoryDetacher.DetachRepository(ctx, serverID, repoID, deleteRepository)
		}
		if err != nil {
			c.finishProjectedAction(actionID)
			if ctx.Err() == nil {
				c.notify(ctx, platform.Notification{ID: "repository-detach." + repoID, Group: "repository-detach." + repoID, Title: c.uiText("feedback.n008", "Działanie wymaga dokończenia"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			}
			return
		}
		c.awaitProjectedAction(actionID)
		title := c.uiText("feedback.detached", "Folder odłączony od FileES")
		if deleteLocal {
			title = c.uiText("feedback.detachedDeleted", "Folder odłączony od FileES i przeniesiony do Kosza")
		}
		if deleteRepository {
			title = c.uiText("feedback.deleted", "Repozytorium trwale odłączone")
		}
		c.notify(ctx, platform.Notification{ID: "repository-detach." + repoID, Group: "repository-detach." + repoID, Title: title, Body: name, Urgency: platform.UrgencyNormal})
	}()
}

// chooseDetachMode asks how to detach: keep the folder, or also delete it
// (owner, 2026-09-28: radio "Zachowaj lokalny folder" / "Usuń również lokalny
// folder"). Without a choice prompter or a detacher able to delete, it falls
// back to the single confirmation that only keeps the folder.
func (c *Controller) chooseDetachMode(ctx context.Context, name, path string) (deleteLocal, chosen bool) {
	chooser, canChoose := c.cfg.Prompter.(platform.ChoicePrompter)
	_, canDelete := c.cfg.RepositoryDetacher.(LocalFolderDetacher)
	if !canChoose || !canDelete {
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{
			PresentationKey: "confirm.detachFolder", PresentationArgs: map[string]string{"name": name, "path": path},
			Title:       "Odłącz folder od FileES",
			Text:        fmt.Sprintf("%s\n%s\n\nSynchronizacja tego folderu zostanie zatrzymana. Pliki użytkownika pozostaną na dysku. Niewysłane dane pozostaną wyłącznie lokalnie. Metadane .svn i .filees oraz ikona FileES zostaną usunięte.\n\nJeśli to punkt zaczepienia w Eksploratorze, zachowane zostaną tylko pliki już pobrane. Niepobrane pozycje znikną z lokalnego folderu. Niczego nie pobierzemy ani nie usuniemy z serwera.", name, path),
			ConfirmText: "Odłącz folder", CancelText: "Anuluj",
		})
		return false, err == nil && confirmed
	}
	value, ok, err := chooser.ChooseOne(ctx, platform.ChoiceRequest{
		PresentationKey: "select.detachFolder", PresentationArgs: map[string]string{"name": name, "path": path},
		Title: "Odłącz folder od FileES",
		Text:  fmt.Sprintf("%s\n%s\n\nSynchronizacja tego folderu zostanie zatrzymana. Metadane .svn i .filees oraz ikona FileES zostaną usunięte. Usunięty folder trafi do Kosza.\n\nJeśli to punkt zaczepienia w Eksploratorze, zachowane zostaną tylko pliki już pobrane. Niepobrane pozycje znikną z lokalnego folderu. Niczego nie pobierzemy ani nie usuniemy z serwera.", name, path),
		Options: []platform.ChoiceOption{
			{Value: "keep", Label: "Zachowaj lokalny folder"},
			{Value: "delete", Label: "Usuń również lokalny folder"},
		},
		Default: "keep", ConfirmText: "Odłącz folder", CancelText: "Anuluj",
	})
	if err != nil || !ok {
		return false, false
	}
	return value == "delete", true
}

// detachDeletingLocal detaches and deletes the folder. When the daemon
// answers that the folder has unpublished changes (REPO-2013), the user
// decides: delete without publishing, or cancel (nothing changes).
func (c *Controller) detachDeletingLocal(ctx context.Context, serverID, repoID, name string) (cancelled bool, err error) {
	detacher := c.cfg.RepositoryDetacher.(LocalFolderDetacher)
	err = detacher.DetachRepositoryDeletingLocal(ctx, serverID, repoID, false)
	var presented presentationError
	if err == nil || !errors.As(err, &presented) {
		return false, err
	}
	if code, _, _, _ := presented.PresentationError(); code != "REPO-2013" {
		return false, err
	}
	confirmed, promptErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{
		PresentationKey: "confirm.detachUnpublished", PresentationArgs: map[string]string{"name": name},
		Title:       "Nieopublikowane zmiany",
		Text:        name + "\n\nMasz lokalne nieopublikowane zmiany. Czy chcesz usunąć folder bez ich publikacji? Folder trafi do Kosza razem z tymi zmianami.",
		ConfirmText: "Usuń bez publikacji", CancelText: "Anuluj",
	})
	if promptErr != nil || !confirmed {
		return true, nil
	}
	return false, detacher.DetachRepositoryDeletingLocal(ctx, serverID, repoID, true)
}

// startLoadDump triggers LOAD_REPOSITORY_DUMP for repoID. First pass: no
// options dialog - always applies the shared ignore policy and keeps the
// full history (RepositoryDumpLoader.LoadDump takes no parameters yet). The
// daemon does the actual swap asynchronously (localrepo.StateReconciling);
// this call only starts it, the same fire-and-forget shape as detach.
func (c *Controller) startLoadDump(ctx context.Context, serverID, repoID string) {
	key := "load-dump:" + serverID + ":" + repoID
	if serverID == "" || repoID == "" || c.cfg.RepositoryDumpLoader == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		repo, ok := findRepo(vm, repoID)
		if !ok || repo.ServerID != serverID || !repo.Attached || !vm.Connected || vm.Stale || !repositoryOwnedByCurrentRealm(vm, repo) {
			return
		}
		name := repo.DisplayName
		if strings.TrimSpace(name) == "" {
			name = repo.ID
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "confirm.restoreArchive", PresentationArgs: map[string]string{"name": name, "path": repo.LocalPath},
			Title:       "Odtwórz z archiwum",
			Text:        fmt.Sprintf("%s\n%s\n\nZawartość tego folderu zostanie zastąpiona danymi z wcześniej skopiowanego tam archiwum. Bieżąca zawartość jest odkładana na bok na czas operacji i usuwana dopiero po potwierdzonym sukcesie.", name, repo.LocalPath),
			ConfirmText: "Odtwórz z archiwum", CancelText: "Anuluj",
		})
		if err != nil || !confirmed {
			return
		}
		latest := c.cfg.ViewModel()
		current, ok := findRepo(latest, repoID)
		if !ok || current.ServerID != serverID || !current.Attached || !latest.Connected || latest.Stale || !repositoryOwnedByCurrentRealm(latest, current) {
			return
		}
		if err := c.cfg.RepositoryDumpLoader.LoadDump(ctx, serverID, repoID); err != nil {
			if ctx.Err() == nil {
				c.notify(ctx, platform.Notification{ID: "repository-load-dump." + repoID, Group: "repository-load-dump." + repoID, Title: c.uiText("feedback.n009", "Nie udało się rozpocząć odtwarzania z archiwum"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			}
			return
		}
		c.notify(ctx, platform.Notification{ID: "repository-load-dump." + repoID, Group: "repository-load-dump." + repoID, Title: c.uiText("feedback.n010", "Odtwarzanie z archiwum rozpoczęte"), Body: name, Urgency: platform.UrgencyNormal})
	}()
}

func (c *Controller) startManageRealmGrants(ctx context.Context, serverID, repoID string) {
	key := "realm-grants." + serverID + "." + repoID
	if serverID == "" || repoID == "" || c.cfg.RealmGrants == nil || c.cfg.RealmGrantBrowser == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		if !vm.CanManageRealmGrants() {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n011", "Zarządzanie dostępem jest niedostępne"), Body: c.uiText("feedback.n012", "Demon FileES nie udostępnia kompletnej obsługi grantów."), Urgency: platform.UrgencyCritical})
			return
		}
		var (
			server app.ServerViewModel
			repo   app.RepoViewModel
			found  bool
		)
		for _, candidate := range vm.Servers {
			if candidate.ID != serverID {
				continue
			}
			server = candidate
			for _, candidateRepo := range candidate.Repos {
				if candidateRepo.ID == repoID {
					repo, found = candidateRepo, true
					break
				}
			}
			break
		}
		if !found || !server.Owns(repo) || !server.CanOfferRepositoryCreation() {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n013", "Nie można zarządzać dostępem"), Body: c.uiText("feedback.n014", "Granty może zmieniać wyłącznie właściciel repozytorium."), Urgency: platform.UrgencyCritical})
			return
		}
		recipients, err := c.cfg.RealmGrants.ListRecipients(ctx, serverID, repoID)
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.n124", "Nie udało się pobrać stref"), err.Error())
			return
		}
		if len(recipients) == 0 {
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "result.noRealms", PresentationArgs: map[string]string{"name": repo.DisplayName}, Title: "Dostęp do „" + repo.DisplayName + "”", Text: "Brak widocznych stref. Odbiorca musi najpierw włączyć widoczność w prywatnym katalogu stref."})
			return
		}
		request := platform.RealmGrantDialogRequest{Title: "Uprawnienia gości — „" + repo.DisplayName + "”", TextKey: "view.grants", Text: "Wybierz gościa i docelowy poziom dostępu. Aktualne uprawnienie jest widoczne w tabeli."}
		known := make(map[string]RealmGrantRecipient, len(recipients))
		for _, recipient := range recipients {
			known[recipient.RealmID] = recipient
			request.Recipients = append(request.Recipients, platform.RealmGrantRecipient{RealmID: recipient.RealmID, Alias: recipient.Alias, Access: recipient.Access, State: recipient.State})
		}
		choice, err := c.cfg.RealmGrantBrowser.ShowRealmGrants(ctx, request)
		if err != nil || choice.Action == platform.RealmGrantDialogClose {
			if err != nil && ctx.Err() == nil {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n015", "Nie udało się otworzyć grantów"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			}
			return
		}
		recipient, ok := known[choice.RealmID]
		if !ok {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n016", "Nieprawidłowy odbiorca"), Body: c.uiText("feedback.n017", "Wybrana strefa nie pochodzi z aktualnego katalogu odbiorców."), Urgency: platform.UrgencyCritical})
			return
		}
		label := strings.TrimSpace(recipient.Alias)
		if label == "" {
			label = recipient.RealmID
		}
		actionText := "nadać dostęp tylko do odczytu"
		presentationKey := "confirm.grantRead"
		if choice.Action == platform.RealmGrantDialogWrite {
			actionText = "nadać dostęp do odczytu i zapisu"
			presentationKey = "confirm.grantWrite"
		} else if choice.Action == platform.RealmGrantDialogRevoke {
			actionText = "cofnąć dostęp"
			presentationKey = "confirm.grantRevoke"
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: presentationKey, PresentationArgs: map[string]string{"realm": label, "name": repo.DisplayName}, Title: "Potwierdź zmianę dostępu", Text: "Czy " + actionText + " strefie „" + label + "” do repozytorium „" + repo.DisplayName + "”?", ConfirmText: "Zastosuj", CancelText: "Anuluj"})
		if err != nil || !confirmed {
			return
		}
		if choice.Action == platform.RealmGrantDialogRevoke {
			err = c.cfg.RealmGrants.Revoke(ctx, serverID, repoID, recipient.RealmID)
		} else {
			access := "r"
			if choice.Action == platform.RealmGrantDialogWrite {
				access = "rw"
			}
			err = c.cfg.RealmGrants.Grant(ctx, serverID, repoID, recipient.RealmID, access)
		}
		if err != nil {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n018", "Nie udało się zmienić dostępu"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			return
		}
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n019", "Dostęp został zaktualizowany"), Body: repo.DisplayName + " — " + label, Urgency: platform.UrgencyNormal})
	}()
}

func (c *Controller) startManagePublicShares(ctx context.Context, serverID, repoID, focusChannelID string, direct bool) {
	key := "public-shares." + serverID + "." + repoID
	if serverID == "" || repoID == "" || c.cfg.PublicShares == nil || c.cfg.PublicShareBrowser == nil || c.cfg.FolderPicker == nil || c.cfg.Prompter == nil {
		return
	}
	if !c.beginOperation(key) {
		c.notify(ctx, platform.Notification{ID: key + ".busy", Group: key, Title: c.uiText("feedback.n020", "Udostępnienia są już otwarte"), Body: c.uiText("feedback.n021", "Dokończ lub anuluj rozpoczęte ustawianie adresu publicznego."), Urgency: platform.UrgencyNormal})
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		for ctx.Err() == nil {
			vm := c.cfg.ViewModel()
			repo, ok := managedPublicShareRepository(vm, serverID, repoID)
			if !ok || !vm.CanManagePublicShares() {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n022", "Udostępnienia publiczne są niedostępne"), Body: c.uiText("feedback.n023", "Kanałami może zarządzać właściciel repozytorium na kliencie z pełną obsługą udostępnień."), Urgency: platform.UrgencyCritical})
				return
			}
			if direct && !projectedPublicShareExists(vm, serverID, repoID, focusChannelID) {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n024", "Udostępnienie nie jest już dostępne"), Body: c.uiText("feedback.n025", "Lista udziałów zmieniła się przed otwarciem."), Urgency: platform.UrgencyNormal})
				return
			}
			var listed PublicShareList
			var err error
			if capable, ok := c.cfg.PublicShares.(PublicShareInvitationManager); ok {
				listed, err = capable.ListPublicSharesWithInvitations(ctx, serverID, repoID)
			} else {
				listed.Shares, err = c.cfg.PublicShares.ListPublicShares(ctx, serverID, repoID)
			}
			shares := listed.Shares
			if err != nil {
				c.reportActionError(ctx, key, c.uiText("feedback.n125", "Nie udało się pobrać udostępnień"), err.Error())
				return
			}
			request := platform.PublicShareDialogRequest{Title: "Udostępnienia publiczne — „" + repo.DisplayName + "”", TextKey: "view.shares", Text: "Kanał otwarty może być chroniony hasłem; kanał zamknięty wysyła odbiorcom osobne zaproszenia i pięciominutowe kody OTP.", ServerID: serverID, RepoID: repoID, RepositoryName: repo.DisplayName, FocusChannelID: focusChannelID, DirectEntry: direct}
			known := make(map[string]PublicShareSummary, len(shares))
			for _, share := range shares {
				known[share.ChannelID] = share
				password := "brak"
				if share.PasswordProtected {
					password = "ustawione"
				}
				revision := "HEAD"
				if share.DoNotFollow != nil {
					revision = "r" + strconv.FormatInt(*share.DoNotFollow, 10)
				}
				recipients := ""
				if len(share.Recipients) > 0 {
					recipients = strings.Join(share.Recipients, ", ")
				}
				request.Shares = append(request.Shares, platform.PublicShareSummary{CanResend: listed.CanManageInvitations && share.State == "active" && len(share.Recipients) > 0, PublicURL: share.PublicURL, ChannelID: share.ChannelID, Address: share.Alias + "/" + share.Slug, State: publicShareStateLabel(share.State), StateKey: publicShareStateKey(share.State), SourceRoot: share.SourceRoot, Recipients: recipients, Password: password, Revision: revision})
			}
			if direct {
				if _, ok := known[focusChannelID]; !ok {
					c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n024", "Udostępnienie nie jest już dostępne"), Body: c.uiText("feedback.n026", "Demon nie zwrócił wskazanego udziału."), Urgency: platform.UrgencyNormal})
					return
				}
			}
			choice, err := c.cfg.PublicShareBrowser.ShowPublicShares(ctx, request)
			if err != nil {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n027", "Nie udało się otworzyć udostępnień"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
				return
			}
			if choice.Action == platform.PublicShareDialogClose {
				return
			}
			var current *PublicShareSummary
			if choice.Action != platform.PublicShareDialogCreate {
				share, exists := known[choice.ChannelID]
				if !exists {
					c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n028", "Nieprawidłowe udostępnienie"), Body: c.uiText("feedback.n029", "Wybrany kanał nie pochodzi z aktualnej listy."), Urgency: platform.UrgencyCritical})
					return
				}
				current = &share
			}
			switch choice.Action {
			case platform.PublicShareDialogCreate, platform.PublicShareDialogEdit:
				if current != nil && current.State != "active" {
					_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.inactiveShare", Title: "Kanał nie jest aktywny", Text: "Cofniętego kanału nie można edytować. Utwórz nowe udostępnienie pod nowym adresem."})
					continue
				}
				declaration, accepted := c.collectPublicShareDeclaration(ctx, repo, current, listed.CanManageInvitations)
				if !accepted {
					return
				}
				if current == nil {
					err = c.cfg.PublicShares.CreatePublicShare(ctx, serverID, declaration)
				} else {
					err = c.cfg.PublicShares.UpdatePublicShare(ctx, serverID, current.ChannelID, declaration)
				}
				zeroBytes(declaration.Password)
			case platform.PublicShareDialogResend:
				if !listed.CanManageInvitations || current.State != "active" || len(current.Recipients) == 0 {
					continue
				}
				confirmed, confirmErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.resendShelf", Title: "Ponów zaproszenie", Text: "Wysłać ponownie zaproszenia wszystkim obecnym odbiorcom, z zapisaną wiadomością? Dotychczasowe linki pozostaną ważne.", ConfirmText: "Wyślij ponownie", CancelText: "Anuluj"})
				if confirmErr != nil || !confirmed {
					continue
				}
				err = c.cfg.PublicShares.UpdatePublicShare(ctx, serverID, current.ChannelID, PublicShareDeclaration{RepoID: repoID, SourceRoot: current.SourceRoot, Slug: current.Slug, Recipients: append([]string(nil), current.Recipients...), DoNotFollow: current.DoNotFollow, Objects: current.Objects, ManageInvitations: true, ResendInvitations: true, InvitationMessage: current.InvitationMessage})
			case platform.PublicShareDialogRevoke:
				if current.State != "active" {
					continue
				}
				confirmed, confirmErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.revokeShare", Title: "Cofnij udostępnienie", Text: "Adres przestanie wydawać pliki, ale pozostanie zarezerwowany i widoczny w historii.", ConfirmText: "Cofnij", CancelText: "Anuluj"})
				if confirmErr != nil || !confirmed {
					continue
				}
				err = c.cfg.PublicShares.RevokePublicShare(ctx, serverID, repoID, current.ChannelID)
			case platform.PublicShareDialogDelete:
				confirmed, confirmErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.deleteShare", Title: "Usuń udostępnienie", Text: "Polityka kanału zostanie usunięta, a jego adres pozostanie trwale zarezerwowany jako tombstone.", ConfirmText: "Usuń", CancelText: "Anuluj"})
				if confirmErr != nil || !confirmed {
					continue
				}
				err = c.cfg.PublicShares.DeletePublicShare(ctx, serverID, repoID, current.ChannelID)
			default:
				return
			}
			if err != nil {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n030", "Nie udało się zmienić udostępnienia"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
				continue
			}
			title := c.uiText("feedback.n031", "Udostępnienie zostało zaktualizowane")
			body := repo.DisplayName
			if choice.Action == platform.PublicShareDialogResend {
				title = c.uiText("feedback.shelfInvitationsQueued", "Zaproszenia przekazano do wysyłki")
				body = c.uiText("feedback.shelfInvitationsQueuedBody", "Serwer wysyła je przez swoją kolejkę poczty. Przyjęcie do kolejki nie potwierdza doręczenia.")
			}
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: title, Body: body, Urgency: platform.UrgencyNormal})
		}
	}()
}

func (c *Controller) startRevokePublicShare(ctx context.Context, serverID, repoID, channelID string) {
	key := "public-share-revoke." + serverID + "." + channelID
	vm := c.cfg.ViewModel()
	if _, ok := managedPublicShareRepository(vm, serverID, repoID); !ok || !vm.CanManagePublicShares() || c.cfg.PublicShares == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	found := false
	for _, share := range vm.PublicShares {
		if share.ServerID == serverID && share.RepoID == repoID && share.ChannelID == channelID && share.State == "active" {
			found = true
			break
		}
	}
	if !found {
		c.endOperation(key)
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.revokeShare", Title: "Cofnij udostępnienie", Text: "Adres przestanie wydawać pliki, ale pozostanie zarezerwowany i widoczny w historii.", ConfirmText: "Cofnij", CancelText: "Anuluj"})
		if err != nil || !confirmed {
			return
		}
		vm := c.cfg.ViewModel()
		valid := false
		for _, share := range vm.PublicShares {
			if share.ServerID == serverID && share.RepoID == repoID && share.ChannelID == channelID && share.State == "active" {
				valid = true
				break
			}
		}
		if !valid || !vm.CanManagePublicShares() {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n032", "Udostępnienie nie jest już aktywne"), Body: c.uiText("feedback.n033", "Lista udziałów zmieniła się przed potwierdzeniem."), Urgency: platform.UrgencyNormal})
			return
		}
		if err := c.cfg.PublicShares.RevokePublicShare(ctx, serverID, repoID, channelID); err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.n126", "Nie udało się cofnąć udostępnienia"), err.Error())
			return
		}
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n034", "Udostępnienie zostało cofnięte"), Urgency: platform.UrgencyNormal})
	}()
}

func (c *Controller) startRevokePublicShares(ctx context.Context, serverID string, channelIDs []string) {
	channelIDs = uniqueNonEmptyStrings(channelIDs)
	key := "public-shares-revoke." + serverID
	vm := c.cfg.ViewModel()
	targets, valid := activeProjectedPublicShares(vm, serverID, channelIDs)
	if !valid || !vm.CanManagePublicShares() || c.cfg.PublicShares == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	for _, target := range targets {
		if _, ok := managedPublicShareRepository(vm, target.ServerID, target.RepoID); !ok {
			c.endOperation(key)
			return
		}
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "confirm.revokeMany", PresentationArgs: map[string]string{"count": strconv.Itoa(len(channelIDs))},
			Title:       "Cofnij udostępnienia",
			Text:        fmt.Sprintf("Wybrane adresy (%d) przestaną wydawać pliki. Każdy pozostanie zarezerwowany i widoczny w historii.", len(channelIDs)),
			ConfirmText: "Cofnij zaznaczone", CancelText: "Anuluj",
		})
		if err != nil || !confirmed {
			return
		}
		vm := c.cfg.ViewModel()
		targets, valid := activeProjectedPublicShares(vm, serverID, channelIDs)
		if !valid || !vm.CanManagePublicShares() {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n035", "Lista udostępnień uległa zmianie"), Body: c.uiText("feedback.n036", "Odśwież panel i wybierz aktywne udostępnienia ponownie."), Urgency: platform.UrgencyNormal})
			return
		}
		for _, target := range targets {
			if _, ok := managedPublicShareRepository(vm, target.ServerID, target.RepoID); !ok {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n035", "Lista udostępnień uległa zmianie"), Body: c.uiText("feedback.n037", "Uprawnienia do jednego z repozytoriów nie są już aktualne."), Urgency: platform.UrgencyNormal})
				return
			}
		}
		succeeded := 0
		failed := make([]string, 0)
		for _, target := range targets {
			if err := c.cfg.PublicShares.RevokePublicShare(ctx, target.ServerID, target.RepoID, target.ChannelID); err != nil {
				failed = append(failed, firstNonBlank(target.Alias+"/"+target.Slug, target.ChannelID))
				continue
			}
			succeeded++
		}
		if succeeded > 0 && c.cfg.Refresh != nil {
			c.cfg.Refresh()
		}
		if len(failed) > 0 {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n038", "Część udostępnień nie została cofnięta"), Body: fmt.Sprintf(c.uiText("feedback.partialRevocation", "Cofnięto %d z %d. Niepowodzenia: %s"), succeeded, len(targets), strings.Join(failed, ", ")), Urgency: platform.UrgencyCritical})
			return
		}
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n039", "Udostępnienia zostały cofnięte"), Body: fmt.Sprintf(c.uiText("feedback.revokedCount", "Cofnięto %d adresów."), succeeded), Urgency: platform.UrgencyNormal})
	}()
}

func (c *Controller) startManageUploadChannels(ctx context.Context, serverID, repoID string, directEntry bool) {
	key := "upload-channels." + serverID + "." + repoID
	if serverID == "" || repoID == "" || c.cfg.UploadChannels == nil || c.cfg.UploadChannelBrowser == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		for ctx.Err() == nil {
			vm := c.cfg.ViewModel()
			repo, ok := managedPublicShareRepository(vm, serverID, repoID)
			if !ok || !vm.CanManageUploadChannels() {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n040", "Półki przyjęcia są niedostępne"), Body: c.uiText("feedback.n041", "Półkę może wystawić właściciel repozytorium na kliencie z pełną obsługą przyjęcia."), Urgency: platform.UrgencyCritical})
				return
			}
			listed, err := c.cfg.UploadChannels.ListUploadChannels(ctx, serverID, repoID)
			if err != nil {
				c.reportActionError(ctx, key, c.uiText("feedback.n127", "Nie udało się pobrać półek przyjęcia"), err.Error())
				return
			}
			request := platform.UploadChannelDialogRequest{Title: "Półki przyjęcia — „" + repo.DisplayName + "”", TextKey: "view.uploads", Text: "Półka jest zawsze zamknięta: wnoszący otrzymują osobne zaproszenia i przesyłają pliki przy pomocy przeglądarki. Domyślnie to zwykła półka, bez preselekcji. Pliki z negatywną rekomendacją antywirusową znajdziesz w folderze Kwarantanna, widocznym w FileES."}
			request.DirectEntry = directEntry
			request.CanManageInvitations = listed.CanManageInvitations
			request.ServerID, request.RepoID, request.RepositoryName = serverID, repoID, repo.DisplayName
			directEntry = false
			known := make(map[string]UploadChannelSummary, len(listed.Channels))
			for _, channel := range listed.Channels {
				known[channel.ChannelID] = channel
				request.Channels = append(request.Channels, platform.UploadChannelSummary{ChannelID: channel.ChannelID, Address: channel.Alias + "/" + channel.Slug, State: publicShareStateLabel(channel.State), StateKey: publicShareStateKey(channel.State), Recipients: strings.Join(channel.Recipients, ", "), RequireOTP: channel.RequireOTP})
			}
			choice, err := c.cfg.UploadChannelBrowser.ShowUploadChannels(ctx, request)
			if err != nil {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n042", "Nie udało się otworzyć półek przyjęcia"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
				return
			}
			if choice.Action == platform.UploadChannelDialogClose {
				return
			}
			var current *UploadChannelSummary
			if choice.Action != platform.UploadChannelDialogCreate {
				channel, exists := known[choice.ChannelID]
				if !exists {
					c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n043", "Nieprawidłowa półka"), Body: c.uiText("feedback.n029", "Wybrany kanał nie pochodzi z aktualnej listy."), Urgency: platform.UrgencyCritical})
					return
				}
				current = &channel
			}
			switch choice.Action {
			case platform.UploadChannelDialogBrowse:
				// The shelf opens over the channel list rather than replacing
				// it: the owner looks at what arrived and comes back to the
				// same place, the way the quarantine review does.
				c.showShelf(ctx, serverID, repoID, *current)
				continue
			case platform.UploadChannelDialogCreate, platform.UploadChannelDialogEdit:
				if current != nil && current.State != "active" {
					_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.inactiveShelf", Title: "Półka nie jest aktywna", Text: "Cofniętej półki nie można edytować. Wystaw nową pod nowym adresem."})
					continue
				}
				declaration, accepted := c.collectUploadChannelDeclaration(ctx, repo, current, listed.CanManageInvitations)
				if !accepted {
					continue
				}
				if current == nil {
					err = c.cfg.UploadChannels.CreateUploadChannel(ctx, serverID, declaration)
				} else {
					err = c.cfg.UploadChannels.UpdateUploadChannel(ctx, serverID, current.ChannelID, declaration)
				}
			case platform.UploadChannelDialogResend:
				if !listed.CanManageInvitations || current.State != "active" {
					continue
				}
				confirmed, confirmErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.resendShelf", Title: "Ponów zaproszenie", Text: "Wysłać ponownie zaproszenia wszystkim obecnym odbiorcom, z zapisaną wiadomością? Dotychczasowe linki pozostaną ważne.", ConfirmText: "Wyślij ponownie", CancelText: "Anuluj"})
				if confirmErr != nil || !confirmed {
					continue
				}
				err = c.cfg.UploadChannels.UpdateUploadChannel(ctx, serverID, current.ChannelID, UploadChannelDeclaration{AuthorityRepoID: repoID, Slug: current.Slug, Recipients: append([]string(nil), current.Recipients...), RequireOTP: current.RequireOTP, InvitationMessage: current.InvitationMessage, ManageInvitations: true, ResendInvitations: true})
			case platform.UploadChannelDialogRevoke:
				if current.State != "active" {
					continue
				}
				confirmed, confirmErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.revokeShelf", Title: "Cofnij półkę", Text: "Adres przestanie przyjmować pliki, ale pozostanie zarezerwowany. Przyjęte przesyłki zostają u Ciebie.", ConfirmText: "Cofnij", CancelText: "Anuluj"})
				if confirmErr != nil || !confirmed {
					continue
				}
				err = c.cfg.UploadChannels.RevokeUploadChannel(ctx, serverID, repoID, current.ChannelID)
			case platform.UploadChannelDialogDelete:
				confirmed, confirmErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.deleteShelf", Title: "Usuń półkę", Text: "Polityka półki zostanie usunięta, a jej adres pozostanie trwale zarezerwowany. Folder z przyjętymi plikami nie jest kasowany.", ConfirmText: "Usuń", CancelText: "Anuluj"})
				if confirmErr != nil || !confirmed {
					continue
				}
				err = c.cfg.UploadChannels.DeleteUploadChannel(ctx, serverID, repoID, current.ChannelID)
			default:
				return
			}
			if err != nil {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n044", "Nie udało się zmienić półki"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
				continue
			}
			title := c.uiText("feedback.n045", "Półka została zaktualizowana")
			body := repo.DisplayName
			if choice.Action == platform.UploadChannelDialogResend {
				title = c.uiText("feedback.shelfInvitationsQueued", "Zaproszenia przekazano do wysyłki")
				body = c.uiText("feedback.shelfInvitationsQueuedBody", "Serwer wysyła je przez swoją kolejkę poczty. Przyjęcie do kolejki nie potwierdza doręczenia.")
			}
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: title, Body: body, Urgency: platform.UrgencyNormal})
		}
	}()
}

// startBrowseShelf reaches the existing browser directly from the shelf row.
// Resolve the exact channel on the server; never substitute the first shelf.
func (c *Controller) startBrowseShelf(ctx context.Context, serverID, shelfID string) {
	parent, ok := c.cfg.ViewModel().ShelfParent(serverID, shelfID)
	key := "upload-channels." + serverID + "." + parent.ID
	if !ok || c.cfg.UploadChannels == nil || c.cfg.Shelf == nil || c.cfg.ShelfBrowser == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		listed, err := c.cfg.UploadChannels.ListUploadChannels(ctx, serverID, parent.ID)
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.n127", "Nie udało się pobrać półek przyjęcia"), c.actionErrorBody(err))
			return
		}
		freshParent, allowed := c.cfg.ViewModel().ShelfParent(serverID, shelfID)
		if !allowed || freshParent.ID != parent.ID {
			return
		}
		var selected UploadChannelSummary
		matches := 0
		for _, channel := range listed.Channels {
			if channel.UploadRepoID == shelfID && channel.ChannelID != "" {
				selected, matches = channel, matches+1
			}
		}
		if matches != 1 {
			c.reportActionError(ctx, key, c.uiText("feedback.n043", "Nieprawidłowa półka"), c.uiText("feedback.n029", "Wybrany kanał nie pochodzi z aktualnej listy."))
			return
		}
		c.showShelf(ctx, serverID, parent.ID, selected)
	}()
}

// showShelf lists one shelf and hands it to the browser.
//
// Modelled on startReviewQuarantine, minus what a shelf does not have: no
// purge announcement, because nothing on a shelf expires, and no loop over
// actions, because looking is the only one for now. It is called inline from
// the channel list, so it does not take an operation of its own — the channel
// dialog already holds one.
func (c *Controller) showShelf(ctx context.Context, serverID, repoID string, shelf UploadChannelSummary) {
	if c.cfg.Shelf == nil || c.cfg.ShelfBrowser == nil {
		return
	}
	key := "shelf." + serverID + "." + shelf.ChannelID
refreshShelf:
	if ctx.Err() != nil {
		return
	}
	listed, err := c.cfg.Shelf.ListShelf(ctx, serverID, shelf.ChannelID)
	if err != nil {
		c.reportActionError(ctx, key, c.uiText("feedback.n132", "Nie udało się odczytać półki"), err.Error())
		return
	}
	name := strings.TrimSpace(shelf.Slug)
	if name == "" {
		name = shelf.ChannelID
	}
	_, downloadable := c.cfg.Shelf.(ShelfDownloader)
	request := platform.ShelfDialogRequest{
		CanFetch: c.canFetchShelf() && downloadable,
		TextKey:  "view.shelf",
		Title:    c.uiText("shelf.title", "Zawartość półki"),
		Text:     c.uiText("shelf.intro", "Pliki wniesione przez zaproszonych. Leżą na serwerze, dopóki ich stąd nie zabierzesz."),
		ServerID: serverID, RepoID: repoID, ChannelID: shelf.ChannelID, ShelfName: name,
	}
	if downloader, ok := c.cfg.Shelf.(ShelfDownloader); ok && request.CanFetch {
		status, err := downloader.ShelfFetch(ctx, serverID, repoID, shelf.ChannelID, "", "", true)
		if err == nil && status.State != "" {
			request.TextPrefix = c.shelfStatusText(status.State) + " · " + status.LocalPath
			if status.Destination != "" && status.State == "complete" {
				request.TextPrefix = c.uiText("shelf.import.complete", "Plik umieszczony w folderze macierzystym") + " · " + status.Destination
			}
		}
		if err == nil {
			request.CanImport = status.CanImport
		}
	}
	for _, item := range listed.Items {
		request.Items = append(request.Items, platform.ShelfItem{
			UploadID: item.UploadID, RepoPath: item.RepoPath, OriginalName: item.OriginalName,
			Size: item.Size, Revision: item.Revision, AcceptedAt: item.AcceptedAt,
		})
	}
	choice, err := c.cfg.ShelfBrowser.ShowShelf(ctx, request)
	if err != nil {
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n133", "Nie udało się otworzyć półki"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
		return
	}
	if choice.Action == platform.ShelfDialogRefresh {
		goto refreshShelf
	}
	if choice.Action == platform.ShelfDialogImportAll {
		if request.CanImport {
			c.importShelfItems(ctx, key, serverID, repoID, shelf.ChannelID, shelf.Slug, request.Items)
		}
		return
	}
	if choice.Action == platform.ShelfDialogFetch || choice.Action == platform.ShelfDialogImport {
		found := false
		for _, item := range request.Items {
			if item.UploadID == choice.UploadID {
				found = true
				break
			}
		}
		if !found {
			c.reportActionError(ctx, key, c.uiText("feedback.n055", "Nie udało się pobrać pliku"), c.uiText("feedback.n053", "Wybrany plik nie pochodzi z aktualnej listy."))
			return
		}
	}
	if choice.Action == platform.ShelfDialogFetch {
		c.downloadShelfItem(ctx, key, serverID, repoID, shelf.ChannelID, choice.UploadID, shelf.Slug)
	}
	if choice.Action == platform.ShelfDialogImport {
		c.downloadShelfItem(ctx, key, serverID, repoID, shelf.ChannelID, choice.UploadID, shelf.Slug, true)
	}
}

func (c *Controller) startReviewQuarantine(ctx context.Context, serverID, repoID string, direct bool) {
	key := "quarantine." + serverID + "." + repoID
	if serverID == "" || repoID == "" || c.cfg.Quarantine == nil || c.cfg.QuarantineBrowser == nil || c.cfg.FolderPicker == nil || c.cfg.Prompter == nil {
		return
	}
	if !c.beginOperation(key) {
		c.notify(ctx, platform.Notification{ID: key + ".busy", Group: key, Title: c.uiText("feedback.n046", "Kwarantanna jest już otwarta"), Body: c.uiText("feedback.n047", "Dokończ przegląd albo zamknij okno."), Urgency: platform.UrgencyNormal})
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		announcedPurge := false
		for ctx.Err() == nil {
			vm := c.cfg.ViewModel()
			repo, ok := managedQuarantineRepository(vm, serverID, repoID)
			if !ok {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n048", "Kwarantanna jest niedostępna"), Body: c.uiText("feedback.n049", "Pliki z negatywną rekomendacją antywirusową może przeglądać tylko właściciel, w aplikacji FileES."), Urgency: platform.UrgencyCritical})
				return
			}
			listed, err := c.cfg.Quarantine.ListQuarantine(ctx, serverID)
			if err != nil {
				c.reportActionError(ctx, key, c.uiText("feedback.n128", "Nie udało się pobrać kwarantanny"), err.Error())
				return
			}
			text := "Pliki z negatywną rekomendacją antywirusową z półek przyjęcia. Pobierz kopię na dysk albo ukryj pozycję. Zamknięcie okna nic nie kasuje. Po 48 godzinach serwer sam usuwa plik."
			if listed.Message != "" {
				text = listed.Message + " " + text
				if !announcedPurge {
					c.notify(ctx, platform.Notification{ID: key + ".purged", Group: key, Title: c.uiText("feedback.n050", "Kwarantanna po TTL"), Body: listed.Message, Urgency: platform.UrgencyNormal})
					announcedPurge = true
				}
			}
			request := platform.QuarantineDialogRequest{TextKey: "view.quarantine", TextPrefix: listed.Message, Title: "Kwarantanna — „" + repo.DisplayName + "”", Text: text, ServerID: serverID, RepoID: repoID, RepositoryName: repo.DisplayName, DirectEntry: direct}
			known := make(map[string]QuarantineItem, len(listed.Items))
			for _, item := range listed.Items {
				known[item.UploadID] = item
				request.Items = append(request.Items, platform.QuarantineItem{
					UploadID: item.UploadID, OriginalName: item.OriginalName, Size: item.Size,
					AVVerdict: item.AVVerdict, RemainingHours: item.RemainingHours,
				})
			}
			choice, err := c.cfg.QuarantineBrowser.ShowQuarantine(ctx, request)
			if err != nil {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n051", "Nie udało się otworzyć kwarantanny"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
				return
			}
			if choice.Action == platform.QuarantineDialogClose {
				return
			}
			current, exists := known[choice.UploadID]
			if !exists {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n052", "Nieprawidłowa pozycja"), Body: c.uiText("feedback.n053", "Wybrany plik nie pochodzi z aktualnej listy."), Urgency: platform.UrgencyCritical})
				return
			}
			switch choice.Action {
			case platform.QuarantineDialogHide:
				if err := c.cfg.Quarantine.HideQuarantine(ctx, serverID, current.UploadID); err != nil {
					c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n054", "Nie udało się ukryć pliku"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
				}
			case platform.QuarantineDialogFetch:
				if err := c.saveQuarantinePayload(ctx, key, serverID, current); err != nil {
					c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n055", "Nie udało się pobrać pliku"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
				}
			default:
				return
			}
		}
	}()
}

func (c *Controller) saveQuarantinePayload(ctx context.Context, key, serverID string, item QuarantineItem) error {
	fetched, err := c.cfg.Quarantine.FetchQuarantine(ctx, serverID, item.UploadID)
	if err != nil {
		return err
	}
	picked, err := c.cfg.FolderPicker.PickFolder(ctx, platform.PickFolderRequest{Title: c.uiText("picker.quarantine", "Wybierz folder na kopię z kwarantanny")})
	if err != nil {
		return err
	}
	if picked.Cancelled || strings.TrimSpace(picked.Path) == "" || !filepath.IsAbs(picked.Path) {
		return nil
	}
	name := quarantineFileName(fetched.OriginalName)
	if name == "plik" {
		name = quarantineFileName(item.OriginalName)
	}
	root := filepath.Clean(picked.Path)
	dest := filepath.Join(root, name)
	if rel, relErr := filepath.Rel(root, dest); relErr != nil || strings.HasPrefix(rel, "..") {
		return errors.New("nazwa pliku jest nieprawidłowa")
	}
	if _, statErr := os.Stat(dest); statErr == nil {
		ok, confirmErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.replaceFile", PresentationArgs: map[string]string{"name": name}, Title: "Plik już istnieje", Text: "Czy zastąpić „" + name + "” w wybranym folderze?", ConfirmText: "Zastąp", CancelText: "Anuluj"})
		if confirmErr != nil || !ok {
			return nil
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if err := os.WriteFile(dest, fetched.Payload, 0600); err != nil {
		return err
	}
	hours := fetched.RemainingHours
	if hours == 0 {
		hours = item.RemainingHours
	}
	c.notify(ctx, platform.Notification{
		ID: key + ".saved", Group: key, Title: c.uiText("feedback.n056", "Zapisano plik z kwarantanny"),
		Body: name + c.uiText("quarantine.remaining", ". Reszta zostanie tu jeszcze przez ") + c.remainingHoursText(hours) + ".", Urgency: platform.UrgencyNormal,
	})
	return nil
}

func quarantineFileName(original string) string {
	name := filepath.Base(strings.ReplaceAll(strings.TrimSpace(original), "\\", "/"))
	if name == "" || name == "." || name == ".." {
		return "plik"
	}
	return name
}

func remainingHoursPhrase(n int) string {
	switch {
	case n <= 0:
		return "mniej niż godzinę"
	case n == 1:
		return "1 godzinę"
	case n%10 >= 2 && n%10 <= 4 && (n%100 < 10 || n%100 >= 20):
		return fmt.Sprintf("%d godziny", n)
	default:
		return fmt.Sprintf("%d godzin", n)
	}
}

func (c *Controller) remainingHoursText(n int) string {
	if c.cfg.Text == nil {
		return remainingHoursPhrase(n)
	}
	switch {
	case n <= 0:
		return c.uiText("quarantine.lessThanHour", "mniej niż godzinę")
	case n == 1:
		return c.uiText("quarantine.oneHour", "1 godzinę")
	case n%10 >= 2 && n%10 <= 4 && (n%100 < 10 || n%100 >= 20):
		return fmt.Sprintf(c.uiText("quarantine.fewHours", "%d godziny"), n)
	default:
		return fmt.Sprintf(c.uiText("quarantine.hours", "%d godzin"), n)
	}
}

func (c *Controller) collectUploadChannelDeclaration(ctx context.Context, repo app.RepoViewModel, current *UploadChannelSummary, canManageInvitations bool) (UploadChannelDeclaration, bool) {
	declaration := UploadChannelDeclaration{AuthorityRepoID: repo.ID}
	if current == nil {
		slug, promptErr := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.uploadSlug", Title: "Adres półki", Text: "Wpisz końcówkę publicznego adresu: 3–64 małe litery, cyfry lub pojedyncze myślniki."})
		if promptErr != nil || slug.Cancelled || strings.TrimSpace(slug.Value) == "" {
			return UploadChannelDeclaration{}, false
		}
		declaration.Slug = strings.ToLower(strings.TrimSpace(slug.Value))
	} else {
		declaration.Slug = current.Slug
	}
	recipientDefault := ""
	if current != nil {
		recipientDefault = strings.Join(current.Recipients, ", ")
	}
	recipients, promptErr := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.contributors", Title: "Wnoszący", Text: "Adresy e-mail oddziel przecinkiem lub średnikiem. Półka nie bywa anonimowa — lista nie może być pusta.", Default: recipientDefault})
	if promptErr != nil || recipients.Cancelled {
		return UploadChannelDeclaration{}, false
	}
	declaration.Recipients = splitRecipients(recipients.Value)
	if len(declaration.Recipients) == 0 {
		_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.contributorRequired", Title: "Potrzeba wnoszącego", Text: "Półka przyjęcia wymaga co najmniej jednego adresu. Anonimowe wniesienie nie istnieje."})
		return UploadChannelDeclaration{}, false
	}
	otp, confirmErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "confirm.uploadOTP",
		Title: "Kod z poczty", Text: "Czy wnoszący ma podać jednorazowy kod z poczty przed wysłaniem pliku?",
		ConfirmText: "Tak", CancelText: "Nie",
	})
	if confirmErr != nil {
		return UploadChannelDeclaration{}, false
	}
	declaration.RequireOTP = otp
	if canManageInvitations {
		initial := ""
		if current != nil {
			initial = current.InvitationMessage
		}
		message, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.shelfMessage", Title: "Wiadomość do zaproszenia", Text: "Opcjonalny tekst dla odbiorców (do 2000 znaków). Edycja wiadomości nie ponawia zaproszeń — służy do tego osobny przycisk.", Default: initial, Multiline: true, MaxLength: 2000})
		if err != nil || message.Cancelled {
			return UploadChannelDeclaration{}, false
		}
		declaration.ManageInvitations = true
		declaration.InvitationMessage = message.Value
	}
	return declaration, true
}

func managedPublicShareRepository(vm app.ViewModel, serverID, repoID string) (app.RepoViewModel, bool) {
	for _, server := range vm.Servers {
		if server.ID != serverID || !server.CanOfferRepositoryCreation() {
			continue
		}
		for _, repo := range server.Repos {
			if repo.ID == repoID && server.Owns(repo) {
				return repo, true
			}
		}
	}
	return app.RepoViewModel{}, false
}

func managedQuarantineRepository(vm app.ViewModel, serverID, repoID string) (app.RepoViewModel, bool) {
	repo, ok := managedPublicShareRepository(vm, serverID, repoID)
	if !ok || repo.Purpose != "upload_trash" || !vm.CanReviewQuarantine() {
		return app.RepoViewModel{}, false
	}
	return repo, true
}

// startBrowseHistory opens Wehikuł czasu. The window reads and exports on its
// own and the daemon authorises each call again, so this gate only decides
// whether the entry may be offered: the daemon must support history and a
// focused repository must be an ordinary one this realm owns. An empty RepoID
// (the tray entry) lets the window offer the choice.
func (c *Controller) startBrowseHistory(ctx context.Context, serverID, repoID string) {
	if c.cfg.HistoryBrowser == nil {
		return
	}
	key := "history." + serverID + "." + repoID
	vm := c.cfg.ViewModel()
	if !vm.CanBrowseHistory() || (repoID != "" && !ownedHistoryRepository(vm, serverID, repoID)) {
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.historyUnavailable", "Wehikuł czasu jest niedostępny"), Body: c.uiText("feedback.historyUnavailableBody", "Historię repozytorium przegląda tylko jego właściciel, gdy demon ją obsługuje."), Urgency: platform.UrgencyNormal})
		return
	}
	if err := c.cfg.HistoryBrowser.OpenHistory(ctx, platform.HistoryOpenRequest{ServerID: serverID, RepoID: repoID}); err != nil {
		c.reportActionError(ctx, key, c.uiText("feedback.historyOpenFailed", "Nie udało się otworzyć Wehikułu czasu"), err.Error())
	}
}

func ownedHistoryRepository(vm app.ViewModel, serverID, repoID string) bool {
	for _, server := range vm.Servers {
		if server.ID != serverID {
			continue
		}
		for _, repo := range server.Repos {
			if repo.ID == repoID && repo.Purpose == "" && server.Owns(repo) {
				return true
			}
		}
	}
	return false
}

func projectedPublicShareExists(vm app.ViewModel, serverID, repoID, channelID string) bool {
	if strings.TrimSpace(channelID) == "" || !vm.PublicSharesKnown {
		return false
	}
	for _, share := range vm.PublicShares {
		if share.ServerID == serverID && share.RepoID == repoID && share.ChannelID == channelID {
			return true
		}
	}
	return false
}

func activeProjectedPublicShares(vm app.ViewModel, serverID string, channelIDs []string) ([]app.PublicShareViewModel, bool) {
	if serverID == "" || len(channelIDs) == 0 || !vm.PublicSharesKnown {
		return nil, false
	}
	byID := make(map[string]app.PublicShareViewModel, len(vm.PublicShares))
	for _, share := range vm.PublicShares {
		if share.ServerID == serverID && share.State == "active" {
			byID[share.ChannelID] = share
		}
	}
	targets := make([]app.PublicShareViewModel, 0, len(channelIDs))
	for _, channelID := range channelIDs {
		share, ok := byID[channelID]
		if !ok {
			return nil, false
		}
		targets = append(targets, share)
	}
	return targets, true
}

func uniqueNonEmptyStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" && value != "/" {
			return value
		}
	}
	return ""
}

func publicShareStateKey(state string) string {
	switch state {
	case "active":
		return "repoState.active"
	case "revoked":
		return "shareState.revoked"
	default:
		return ""
	}
}

func publicShareStateLabel(state string) string {
	switch state {
	case "active":
		return "aktywne"
	case "revoked":
		return "cofnięte"
	default:
		return state
	}
}

func (c *Controller) collectPublicShareDeclaration(ctx context.Context, repo app.RepoViewModel, current *PublicShareSummary, canManageInvitations bool) (PublicShareDeclaration, bool) {
	if !repo.Attached || !filepath.IsAbs(repo.LocalPath) {
		_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.localCopyRequired", Title: "Najpierw połącz repozytorium", Text: "Utworzenie lub edycja udostępnienia wymaga lokalnej kopii roboczej, z której można wybrać folder źródłowy."})
		return PublicShareDeclaration{}, false
	}
	initialDir := repo.LocalPath
	pickerTitle := c.uiText("picker.share", "Wybierz folder udostępnienia")
	if current != nil {
		candidate := filepath.Join(repo.LocalPath, filepath.FromSlash(current.SourceRoot))
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			initialDir = candidate
		} else {
			pickerTitle = c.uiText("picker.shareMissing", "Folder udziału już nie istnieje — wskaż nowy folder")
		}
	}
	picked, err := c.cfg.FolderPicker.PickFolder(ctx, platform.PickFolderRequest{Title: pickerTitle, InitialDir: initialDir})
	if err != nil {
		_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.folderPickerFailed", PresentationArgs: map[string]string{"body": err.Error()}, Title: "Nie udało się otworzyć wyboru folderu", Text: err.Error()})
		return PublicShareDeclaration{}, false
	}
	if picked.Cancelled {
		return PublicShareDeclaration{}, false
	}
	objects, sourceRoot, err := publicShareObjects(repo.LocalPath, picked.Path, current)
	if err != nil {
		_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.folderShareFailed", PresentationArgs: map[string]string{"body": err.Error()}, Title: "Nie można udostępnić folderu", Text: err.Error()})
		return PublicShareDeclaration{}, false
	}
	declaration := PublicShareDeclaration{RepoID: repo.ID, SourceRoot: sourceRoot, Objects: objects}
	if current == nil {
		slug, promptErr := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.shareSlug", Title: "Adres udostępnienia", Text: "Wpisz końcówkę publicznego adresu: 3–64 małe litery, cyfry lub pojedyncze myślniki."})
		if promptErr != nil || slug.Cancelled || strings.TrimSpace(slug.Value) == "" {
			return PublicShareDeclaration{}, false
		}
		declaration.Slug = strings.ToLower(strings.TrimSpace(slug.Value))
	} else {
		declaration.Slug = current.Slug
	}
	recipientDefault := ""
	if current != nil {
		recipientDefault = strings.Join(current.Recipients, ", ")
	}
	recipients, promptErr := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.recipients", Title: "Odbiorcy", Text: "Opcjonalne adresy e-mail oddziel przecinkiem lub średnikiem. Puste pole tworzy kanał otwarty.", Default: recipientDefault})
	if promptErr != nil || recipients.Cancelled {
		return PublicShareDeclaration{}, false
	}
	declaration.Recipients = splitRecipients(recipients.Value)
	if canManageInvitations {
		declaration.ManageInvitations = true
		if len(declaration.Recipients) > 0 {
			initial := ""
			if current != nil {
				initial = current.InvitationMessage
			}
			message, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.shelfMessage", Title: "Wiadomość do zaproszenia", Text: "Opcjonalny tekst dla odbiorców (do 2000 znaków). Edycja wiadomości nie ponawia zaproszeń — służy do tego osobny przycisk.", Default: initial, Multiline: true, MaxLength: 2000})
			if err != nil || message.Cancelled {
				return PublicShareDeclaration{}, false
			}
			declaration.InvitationMessage = message.Value
		}
	}
	if len(declaration.Recipients) == 0 {
		if current != nil && current.PasswordProtected {
			keep, confirmErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.keepSharePassword", Title: "Hasło udostępnienia", Text: "Czy zachować obecne hasło? Wybierz Nie, aby je zmienić albo usunąć.", ConfirmText: "Zachowaj", CancelText: "Zmień lub usuń"})
			if confirmErr != nil {
				return PublicShareDeclaration{}, false
			}
			declaration.KeepPassword = keep
		}
		if !declaration.KeepPassword {
			password, passwordErr := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.password", Title: "Hasło udostępnienia", Text: "Opcjonalne wspólne hasło kanału otwartego. Pozostaw puste, aby nie wymagać hasła.", Secret: true})
			if passwordErr != nil || password.Cancelled {
				return PublicShareDeclaration{}, false
			}
			declaration.Password = []byte(password.Value)
		}
	}
	revisionDefault := ""
	if current != nil && current.DoNotFollow != nil {
		revisionDefault = strconv.FormatInt(*current.DoNotFollow, 10)
	}
	revision, revisionErr := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.revision", Title: "Wersja plików", Text: "Puste pole śledzi HEAD. Wpisz numer rewizji, aby zamrozić udostępnienie.", Default: revisionDefault})
	if revisionErr != nil || revision.Cancelled {
		zeroBytes(declaration.Password)
		return PublicShareDeclaration{}, false
	}
	if value := strings.TrimSpace(strings.TrimPrefix(strings.ToLower(revision.Value), "r")); value != "" {
		parsed, parseErr := strconv.ParseInt(value, 10, 64)
		if parseErr != nil || parsed < 1 {
			zeroBytes(declaration.Password)
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.invalidRevision", Title: "Nieprawidłowa rewizja", Text: "Podaj dodatni numer rewizji albo pozostaw pole puste."})
			return PublicShareDeclaration{}, false
		}
		declaration.DoNotFollow = &parsed
	}
	return declaration, true
}

func publicShareObjects(repoRoot, selected string, current *PublicShareSummary) ([]PublicShareObject, string, error) {
	repoRoot = filepath.Clean(repoRoot)
	selected = filepath.Clean(selected)
	relRoot, err := filepath.Rel(repoRoot, selected)
	if err != nil {
		return nil, "", fmt.Errorf("nie można porównać wybranego folderu z kopią roboczą: %w", err)
	}
	if relRoot == ".." || strings.HasPrefix(relRoot, ".."+string(filepath.Separator)) || filepath.IsAbs(relRoot) {
		return nil, "", errors.New("wybierz folder wewnątrz kopii roboczej")
	}
	for _, metadata := range []string{".svn", ".filees"} {
		if relRoot == metadata || strings.HasPrefix(relRoot, metadata+string(filepath.Separator)) {
			return nil, "", errors.New("folder metadanych kopii roboczej nie może być udostępniony")
		}
	}
	info, err := os.Stat(selected)
	if err != nil || !info.IsDir() {
		return nil, "", errors.New("wybrany folder nie istnieje")
	}
	knownIDs := map[string]string{}
	if current != nil {
		for _, object := range current.Objects {
			knownIDs[object.RepoPath] = object.PublicID
		}
	}
	objects := make([]PublicShareObject, 0)
	err = filepath.WalkDir(selected, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() && (entry.Name() == ".svn" || entry.Name() == ".filees") {
			return filepath.SkipDir
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("łącza symboliczne nie mogą należeć do udostępnienia: %s", path)
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return infoErr
		}
		repoPath, relErr := filepath.Rel(repoRoot, path)
		if relErr != nil {
			return relErr
		}
		displayName, relErr := filepath.Rel(selected, path)
		if relErr != nil {
			return relErr
		}
		repoPath, displayName = filepath.ToSlash(repoPath), filepath.ToSlash(displayName)
		size := info.Size()
		objects = append(objects, PublicShareObject{PublicID: knownIDs[repoPath], RepoPath: repoPath, DisplayName: displayName, Size: &size})
		if len(objects) > 4096 {
			return errors.New("folder zawiera więcej niż 4096 plików")
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return objects, filepath.ToSlash(relRoot), nil
}

func splitRecipients(value string) []string {
	fields := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' || r == '\n' || r == '\r' })
	result := make([]string, 0, len(fields))
	seen := map[string]bool{}
	for _, field := range fields {
		field = strings.TrimSpace(field)
		key := strings.ToLower(field)
		if field != "" && !seen[key] {
			seen[key] = true
			result = append(result, field)
		}
	}
	return result
}

func zeroBytes(value []byte) {
	for i := range value {
		value[i] = 0
	}
}

func (c *Controller) startSetRealmVisibility(ctx context.Context, serverID string) {
	key := "realm-visibility." + serverID
	if serverID == "" || c.cfg.RealmGrants == nil || c.cfg.RealmGrantBrowser == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		if !vm.CanSetRealmVisibility() {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n057", "Widoczność strefy jest niedostępna"), Body: c.uiText("feedback.n058", "Demon FileES nie obsługuje katalogu stref."), Urgency: platform.UrgencyCritical})
			return
		}
		var server app.ServerViewModel
		found := false
		for _, candidate := range vm.Servers {
			if candidate.ID == serverID {
				server, found = candidate, true
				break
			}
		}
		if !found || strings.TrimSpace(server.RealmID) == "" || strings.TrimSpace(server.RealmAlias) == "" {
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.realmUnavailable", Title: "Tożsamość strefy nie jest jeszcze dostępna", Text: "FileES nie otrzymał aliasu istniejącej strefy z serwera. Odświeżenie projekcji jest wymagane przed zmianą widoczności; nie ustawiaj nowego aliasu dla tej strefy."})
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n059", "Nie można zmienić widoczności"), Body: c.uiText("feedback.n060", "Serwer nie przekazał tożsamości istniejącej strefy; wymagane jest odświeżenie projekcji."), Urgency: platform.UrgencyCritical})
			return
		}
		choice, err := c.cfg.RealmGrantBrowser.ShowRealmVisibility(ctx, platform.RealmVisibilityDialogRequest{RealmName: server.RealmAlias, Title: fmt.Sprintf(c.uiText("visibility.title", "Widoczność strefy „%s”"), server.RealmAlias), Text: c.uiText("visibility.body", "Widoczna strefa może zostać wybrana jako odbiorca grantu. Nie ujawnia to repozytoriów ani istniejących dostępów. Tak — widoczna; Nie — ukryta; Anuluj — bez zmian.")})
		if err != nil || choice.Action == platform.RealmVisibilityDialogClose {
			if err != nil && ctx.Err() == nil {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n061", "Nie udało się otworzyć widoczności strefy"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			}
			return
		}
		if choice.Action != platform.RealmVisibilityDialogListed && choice.Action != platform.RealmVisibilityDialogPrivate {
			return
		}
		visibility := string(choice.Action)
		description := "ukryć strefę w katalogu odbiorców"
		presentationKey := "confirm.realmPrivate"
		if choice.Action == platform.RealmVisibilityDialogListed {
			description = "pokazać strefę w prywatnym katalogu odbiorców"
			presentationKey = "confirm.realmListed"
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: presentationKey, Title: "Potwierdź widoczność strefy", Text: "Czy " + description + "?", ConfirmText: "Zastosuj", CancelText: "Anuluj"})
		if err != nil || !confirmed {
			return
		}
		if err := c.cfg.RealmGrants.SetVisibility(ctx, serverID, visibility); err != nil {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n062", "Nie udało się zmienić widoczności"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			return
		}
		body := c.uiText("feedback.hidden", "Strefa jest teraz ukryta.")
		if choice.Action == platform.RealmVisibilityDialogListed {
			body = c.uiText("feedback.listed", "Strefa jest teraz widoczna dla innych aktywnych stref.")
		}
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n063", "Widoczność strefy została zmieniona"), Body: body, Urgency: platform.UrgencyNormal})
	}()
}

func (c *Controller) startSetSessionTimeout(ctx context.Context, serverID string) {
	key := "session-timeout." + serverID
	if serverID == "" || c.cfg.SessionTimeouts == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		if !c.cfg.ViewModel().CanSetSessionTimeout() {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n064", "Nie można teraz zmienić limitu czasu"), Body: c.uiText("feedback.n065", "Ta wersja FileES nie pozwala ustawić, jak długo czekać na wysyłkę i pobieranie."), Urgency: platform.UrgencyCritical})
			return
		}
		current := 30
		for _, server := range c.cfg.ViewModel().Servers {
			if server.ID == serverID && server.SessionTimeoutMin > 0 {
				current = server.SessionTimeoutMin
				break
			}
		}
		prompted, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.timeout",
			Title:   "Limit czasu wysyłki i pobierania",
			Text:    "Ile minut FileES ma czekać, aż jedno wysłanie lub pobranie na tym serwerze się skończy? Zwykle 30. Przy wolnym łączu duże pliki mogą potrzebować więcej. Od 1 do 1440.",
			Default: strconv.Itoa(current),
		})
		if err != nil || prompted.Cancelled {
			return
		}
		minutes, convErr := strconv.Atoi(strings.TrimSpace(prompted.Value))
		if convErr != nil {
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.invalidTimeout", Title: "Nieprawidłowy limit", Text: "Podaj liczbę minut od 1 do 1440."})
			return
		}
		actionID := c.startProjectedAction(app.PendingAction{
			Kind:                      string(platform.SettingsDialogSessionTimeout),
			ServerID:                  serverID,
			Label:                     c.uiText("pending.timeout", "Zapisywanie limitu czasu"),
			ExpectedSessionTimeoutMin: minutes,
		})
		saved, setErr := c.cfg.SessionTimeouts.SetSessionTimeout(ctx, serverID, minutes)
		if setErr != nil {
			c.finishProjectedAction(actionID)
			title, body, urgency := c.operationErrorPresentation(c.uiText("error.timeoutOperation", "limit czasu wysyłki"), setErr, c.uiText)
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: title, Body: body, Urgency: urgency})
			return
		}
		c.awaitProjectedAction(actionID)
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n066", "Zapisano limit czasu"), Body: c.uiText("feedback.n067", "FileES będzie czekał do ") + strconv.Itoa(saved) + c.uiText("feedback.timeoutSuffix", " min na jedno wysłanie lub pobranie."), Urgency: platform.UrgencyNormal})
	}()
}

func (c *Controller) startSetRealmBranding(ctx context.Context, serverID string) {
	key := "realm-branding." + serverID
	if serverID == "" || c.cfg.RealmBranding == nil || c.cfg.Picker == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		if !vm.CanSetRealmBranding() {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n068", "Wygląd udziałów jest niedostępny"), Body: c.uiText("feedback.n069", "Demon FileES nie obsługuje brandingu strefy."), Urgency: platform.UrgencyCritical})
			return
		}
		current, err := c.cfg.RealmBranding.PublicBranding(ctx, serverID)
		if err != nil {
			c.reportActionError(ctx, key, c.uiText("feedback.n129", "Nie udało się pobrać wyglądu udziałów"), err.Error())
			return
		}
		color, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.color", Title: "Kolor udziałów publicznych", Text: "Podaj kolor wiodący w zapisie #RRGGBB.", Default: current.LeadingColor, Placeholder: realmbranding.DefaultLeadingColor})
		if err != nil || color.Cancelled {
			return
		}
		requested := current
		requested.LeadingColor = strings.ToUpper(strings.TrimSpace(color.Value))
		choose, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.chooseLogo", Title: "Logo udziałów publicznych", Text: "Czy wybrać nowe logo PNG lub JPEG? Logo zostanie proporcjonalnie dopasowane do pola po prawej stronie nagłówka.", ConfirmText: "Wybierz logo", CancelText: "Bez nowego logo"})
		if err != nil {
			return
		}
		if choose {
			home, homeErr := os.UserHomeDir()
			if homeErr != nil {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n070", "Nie udało się otworzyć wyboru logo"), Body: homeErr.Error(), Urgency: platform.UrgencyCritical})
				return
			}
			picked, pickErr := c.cfg.Picker.PickFiles(ctx, platform.PickFilesRequest{Title: c.uiText("picker.logo", "Wybierz logo PNG lub JPEG"), InitialDir: home, AllowOutsideRoot: true})
			if pickErr != nil {
				_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.logoPickerFailed", PresentationArgs: map[string]string{"body": pickErr.Error()}, Title: "Nie udało się wybrać logo", Text: pickErr.Error()})
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n071", "Nie udało się wybrać logo"), Body: pickErr.Error(), Urgency: platform.UrgencyCritical})
				return
			}
			if picked.Cancelled || len(picked.Paths) == 0 {
				return
			}
			info, statErr := os.Stat(picked.Paths[0])
			if statErr != nil || info.Size() < 1 || info.Size() > realmbranding.MaxLogoInputBytes {
				message := "Wybierz plik PNG lub JPEG o rozmiarze do 16 MiB."
				if statErr != nil {
					message = statErr.Error()
				}
				_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.invalidLogo", PresentationArgs: map[string]string{"body": message}, Title: "Logo jest nieprawidłowe", Text: message})
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n072", "Logo jest nieprawidłowe"), Body: message, Urgency: platform.UrgencyCritical})
				return
			}
			raw, readErr := os.ReadFile(picked.Paths[0])
			if readErr != nil {
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n073", "Nie udało się odczytać logo"), Body: readErr.Error(), Urgency: platform.UrgencyCritical})
				return
			}
			requested, err = realmbranding.PrepareLogo(requested.LeadingColor, http.DetectContentType(raw), raw)
			if err != nil {
				_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.invalidLogo", PresentationArgs: map[string]string{"body": err.Error()}, Title: "Logo jest nieprawidłowe", Text: err.Error()})
				c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n072", "Logo jest nieprawidłowe"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
				return
			}
		} else if current.LogoBase64 != "" {
			remove, removeErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "dialog.removeLogo", Title: "Obecne logo", Text: "Czy usunąć obecne logo? Wybierz Nie, aby je zachować.", ConfirmText: "Usuń logo", CancelText: "Zachowaj"})
			if removeErr != nil {
				return
			}
			if remove {
				requested.LogoMediaType, requested.LogoBase64 = "", ""
			}
		}
		requested, err = realmbranding.Normalize(requested)
		if err != nil {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n074", "Wygląd udziałów jest nieprawidłowy"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			return
		}
		if _, err := c.cfg.RealmBranding.SetPublicBranding(ctx, serverID, requested); err != nil {
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.brandingFailed", PresentationArgs: map[string]string{"body": err.Error()}, Title: "Nie udało się zapisać wyglądu udziałów", Text: err.Error()})
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n075", "Nie udało się zapisać wyglądu udziałów"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			return
		}
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n076", "Wygląd udziałów został zapisany"), Body: c.uiText("feedback.n077", "Kolor i logo obowiązują we wszystkich publicznych udziałach tej strefy."), Urgency: platform.UrgencyNormal})
	}()
}

func repositoryOwnedByCurrentRealm(vm app.ViewModel, repo app.RepoViewModel) bool {
	for _, server := range vm.Servers {
		if server.ID == repo.ServerID {
			return server.Owns(repo) && server.CanOfferRepositoryCreation()
		}
	}
	return false
}

func (c *Controller) startStackLifecycle(ctx context.Context, restart bool) {
	key := "stack-lifecycle"
	if c.cfg.Stack == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		if !vm.Connected || vm.Stale || (restart && !vm.CanRestartFileES()) || (!restart && !vm.CanShutdownFileES()) {
			return
		}
		request := platform.ConfirmRequest{
			PresentationKey: "dialog.restart",
			Title:           "Uruchom FileES ponownie",
			Text:            "Daemon kontrolowanie zakończy bieżące operacje i opróżni kolejkę zmian, po czym daemon i GUI uruchomią się ponownie.",
			ConfirmText:     "Uruchom ponownie", CancelText: "Anuluj",
		}
		if !restart {
			request = platform.ConfirmRequest{
				PresentationKey: "dialog.shutdown",
				Title:           "Zamknij FileES",
				Text:            "Synchronizacja zostanie zatrzymana, a daemon i GUI zamknięte. Zmiany wykonane później zostaną wykryte przy następnym uruchomieniu FileES.",
				ConfirmText:     "Zamknij FileES", CancelText: "Anuluj",
			}
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, request)
		if err != nil || !confirmed {
			return
		}
		if restart && c.cfg.PrepareRestart != nil {
			c.cfg.PrepareRestart()
		}
		if restart {
			err = c.cfg.Stack.RestartFileES(ctx)
		} else {
			err = c.cfg.Stack.ShutdownFileES(ctx)
		}
		if err != nil {
			if restart && c.cfg.AbortRestart != nil {
				c.cfg.AbortRestart()
			}
			if ctx.Err() == nil {
				c.notify(ctx, platform.Notification{ID: "stack-lifecycle", Group: "stack-lifecycle", Title: c.uiText("feedback.n078", "Nie udało się zmienić stanu FileES"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			}
			return
		}
		if restart && c.cfg.Restart != nil {
			c.cfg.Restart()
		}
		if !restart && c.cfg.Shutdown != nil {
			c.cfg.Shutdown()
		}
	}()
}

func (c *Controller) startCreateRepository(ctx context.Context, serverID string) {
	c.startCreateRepositoryAt(ctx, serverID, "")
}

func (c *Controller) startCreateRepositoryAt(ctx context.Context, serverID, selectedPath string) {
	key := "create-repository:" + serverID
	if serverID == "" || c.cfg.FolderPicker == nil || c.cfg.Prompter == nil || c.cfg.RepositoryCreator == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		operationHeld := true
		defer func() {
			if operationHeld {
				c.endOperation(key)
			}
		}()
		vm := c.cfg.ViewModel()
		var server *app.ServerViewModel
		for i := range vm.Servers {
			if vm.Servers[i].ID == serverID {
				server = &vm.Servers[i]
				break
			}
		}
		if !vm.Connected || vm.Stale || server == nil || server.Detached || !server.CanOfferRepositoryCreation() {
			return
		}
		picked := platform.PickFolderResult{Path: selectedPath}
		var err error
		if selectedPath == "" {
			picked, err = c.cfg.FolderPicker.PickFolder(ctx, platform.PickFolderRequest{Title: c.uiText("picker.create", "Wybierz folder dla nowego repozytorium FileES")})
		} else if !explorerAddAllowed(vm, selectedPath) {
			c.explorerUnavailable(ctx, selectedPath)
			return
		}
		if err != nil {
			c.repositoryCreationFailure(ctx, err)
			return
		}
		if picked.Cancelled || strings.TrimSpace(picked.Path) == "" {
			return
		}
		name := filepath.Base(filepath.Clean(picked.Path))
		prompted, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.repositoryName", Title: "Nowe repozytorium FileES", Text: "Nazwa repozytorium:", Default: name})
		if err != nil {
			c.repositoryCreationFailure(ctx, err)
			return
		}
		if prompted.Cancelled {
			return
		}
		displayName := strings.TrimSpace(prompted.Value)
		if displayName == "" {
			displayName = name
		}
		archivePath := ""
		archiveCreator, supportsArchive := c.cfg.RepositoryCreator.(RepositoryArchiveCreator)
		chooser, hasChoice := c.cfg.Prompter.(platform.ChoicePrompter)
		entries, folderErr := os.ReadDir(picked.Path)
		empty := (folderErr == nil && len(entries) == 0) || errors.Is(folderErr, os.ErrNotExist)
		if empty && supportsArchive && hasChoice && c.cfg.Picker != nil && vm.HasCap("repo.create_archive") {
			choice, chosen, err := chooser.ChooseOne(ctx, platform.ChoiceRequest{
				PresentationKey: "select.createArchive", Title: "Zawartość nowego repozytorium", Text: "Folder jest pusty. Utworzyć puste repozytorium czy odtworzyć projekt i historię z archiwum SVN?",
				Options: []platform.ChoiceOption{{Value: "empty", Label: "Puste repozytorium"}, {Value: "archive", Label: "Odtwórz z archiwum SVN"}}, Default: "empty", ConfirmText: "Dalej", CancelText: "Anuluj",
			})
			if err != nil {
				c.repositoryCreationFailure(ctx, err)
				return
			}
			if !chosen {
				return
			}
			if choice == "archive" {
				file, err := c.cfg.Picker.PickFiles(ctx, platform.PickFilesRequest{Title: c.uiText("picker.archive", "Wybierz archiwum SVN spoza nowego folderu"), InitialDir: filepath.Dir(picked.Path), AllowOutsideRoot: true})
				if err != nil {
					c.repositoryCreationFailure(ctx, err)
					return
				}
				if file.Cancelled || len(file.Paths) == 0 {
					return
				}
				if len(file.Paths) != 1 {
					c.repositoryCreationFailure(ctx, errors.New("wybierz jedno archiwum SVN"))
					return
				}
				archivePath = file.Paths[0]
			} else if choice != "empty" {
				return
			}
		}
		confirmKey := "dialog.createRepository"
		confirmText := fmt.Sprintf("Serwer: %s\nNazwa: %s\nFolder: %s\nDostęp: odczyt i zapis\n\nUtworzyć repozytorium i rozpocząć synchronizację?", server.ID, displayName, picked.Path)
		if archivePath != "" {
			confirmKey = "dialog.createArchive"
			confirmText = fmt.Sprintf("Serwer: %s\nNazwa: %s\nFolder: %s\nArchiwum: %s\n\nUtworzyć nowe repozytorium z treścią i historią archiwum? Plik źródłowy pozostanie bez zmian. Synchronizacja ruszy po zakończeniu importu.", server.ID, displayName, picked.Path, archivePath)
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: confirmKey, PresentationArgs: map[string]string{"server": server.ID, "name": displayName, "path": picked.Path, "archive": archivePath}, Title: "Utwórz repozytorium FileES", Text: confirmText, ConfirmText: "Utwórz", CancelText: "Anuluj"})
		if err != nil {
			c.repositoryCreationFailure(ctx, err)
			return
		}
		if !confirmed {
			return
		}
		// Re-check live authority immediately before the mutating IPC request.
		latest := c.cfg.ViewModel()
		allowed, found := latest.Connected && !latest.Stale, false
		for _, candidate := range latest.Servers {
			if candidate.ID == serverID {
				found = true
				allowed = allowed && !candidate.Detached && candidate.CanOfferRepositoryCreation()
				break
			}
		}
		if !allowed || !found || (selectedPath != "" && !explorerAddAllowed(latest, selectedPath)) {
			return
		}
		if archivePath != "" && !latest.HasCap("repo.create_archive") {
			return
		}
		// Shown before the request, not after: creating the repository on the
		// server takes tens of seconds, and nothing on screen during them read
		// as a hang (Fedora acceptance, 2026-09-24).
		progressArgs := map[string]string{"name": displayName, "path": picked.Path}
		closeServerStage := c.showProgressKey(ctx, "progress.createRepository.server", progressArgs, "Tworzenie repozytorium", displayName+" — tworzenie repozytorium na serwerze…")
		var operationID string
		if archivePath != "" {
			operationID, err = archiveCreator.CreateRepositoryFromArchive(ctx, serverID, displayName, picked.Path, archivePath)
		} else {
			operationID, err = c.cfg.RepositoryCreator.CreateRepository(ctx, serverID, displayName, picked.Path)
		}
		if err != nil {
			closeServerStage()
			c.repositoryCreationFailure(ctx, err)
			return
		}
		c.notify(ctx, platform.Notification{ID: "repository-create." + serverID, Group: "repository-create." + serverID, Title: c.uiText("feedback.n079", "Tworzenie repozytorium rozpoczęte"), Body: displayName + c.uiText("feedback.operation", " — operacja ") + operationID, Urgency: platform.UrgencyNormal})
		// The mutating request has returned a durable operation ID. Release the
		// short UI de-duplication gate before the potentially long monitor loop;
		// the daemon lifecycle store, not this in-memory GUI mutex, owns overlap
		// and retry safety from this point onward.
		c.endOperation(key)
		operationHeld = false
		// The picker has closed and the import runs for tens of seconds, during
		// which the tray legitimately shows transient states. Without a window
		// the user is left staring at those and reading them as failures.
		updateImport, closeImport := c.showUpdatableProgressKey(ctx, "progress.createRepository.import", progressArgs, "Tworzenie repozytorium", displayName+" — trwa import początkowy…")
		defer closeImport()
		closeServerStage()
		c.awaitCreationOutcome(ctx, serverID, displayName, operationID, updateImport)
		// "attached" only means the working copy is bound; the initial import
		// keeps pushing after that. Hold the window for the rest of it.
		c.awaitRepositorySettled(ctx, picked.Path)
	}()
}

// startPairMobileDevice delegates the protected PIN/token/QR flow to the
// selected desktop implementation. Unlike repository creation, there is no
// daemon-side lifecycle to poll afterward; Launch owns the user-facing window
// until it closes or the token expires.
func (c *Controller) startPairMobileDevice(ctx context.Context, serverID string) {
	key := "pair-mobile:" + serverID
	if serverID == "" || c.cfg.MobilePairer == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		if !vm.Connected || vm.Stale {
			return
		}
		if err := c.cfg.MobilePairer.Launch(ctx, serverID); err != nil {
			if ctx.Err() == nil {
				c.notify(ctx, platform.Notification{ID: "pair-mobile." + serverID, Group: "pair-mobile." + serverID, Title: c.uiText("feedback.n080", "Nie można sparować urządzenia mobilnego"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			}
		}
	}()
}

// showProgress opens the "still working" window and returns its closer. The
// returned function is always safe to call, so callers can `defer` it without
// a nil check.
//
// Every failure path here is deliberately silent. This window explains a wait;
// it never gates, decides or reports anything, so a missing zenity or a
// PowerShell that would not start must not turn a working import into a
// user-visible error.
func (c *Controller) showProgress(ctx context.Context, title, text string) func() {
	return c.showProgressKey(ctx, "", nil, title, text)
}

// showProgressKey is showProgress with a presentation key, so the Wails
// overlay can word the stage in the interface language.
func (c *Controller) showProgressKey(ctx context.Context, key string, args map[string]string, title, text string) func() {
	if c.cfg.Progress == nil {
		return func() {}
	}
	close, err := c.cfg.Progress.ShowProgress(ctx, platform.ProgressRequest{PresentationKey: key, PresentationArgs: args, Title: title, Text: text})
	if err != nil || close == nil {
		return func() {}
	}
	return close
}

// showUpdatableProgressKey is showProgressKey for a wait whose progress the
// daemon measures. A presenter without ProgressUpdater gets the plain wait and
// the update is a no-op; both returned functions are always safe to call.
func (c *Controller) showUpdatableProgressKey(ctx context.Context, key string, args map[string]string, title, text string) (func(platform.ProgressMeasure), func()) {
	updater, ok := c.cfg.Progress.(platform.ProgressUpdater)
	if !ok {
		return func(platform.ProgressMeasure) {}, c.showProgressKey(ctx, key, args, title, text)
	}
	update, close, err := updater.ShowUpdatableProgress(ctx, platform.ProgressRequest{PresentationKey: key, PresentationArgs: args, Title: title, Text: text})
	if err != nil || close == nil {
		return func(platform.ProgressMeasure) {}, func() {}
	}
	if update == nil {
		update = func(platform.ProgressMeasure) {}
	}
	return update, close
}

// awaitRepositorySettled blocks while the working copy at localPath still has
// work in flight, so a progress window closes when the *user's* wait ends.
//
// The lifecycle poll behind repository creation returns at "attached", which is
// when the daemon has bound the working copy — not when it has finished pushing
// its contents. Closing the window there put it back on screen for a fraction
// of the real wait and left the tray showing the busy clock alone, which is the
// state this window exists to explain.
//
// Busy is read exactly as the tray reads it (RepoViewModel.CurrentOp, plus the
// two transient startup states), so the window and the icon can never disagree.
// The wait is bounded: an unknown repo, a stalled daemon or a missing
// ViewModel must not pin a window on screen forever.
func (c *Controller) awaitRepositorySettled(ctx context.Context, localPath string) {
	if c.cfg.ViewModel == nil || strings.TrimSpace(localPath) == "" {
		return
	}
	timeout := c.cfg.CreationStatusPollTimeout
	if timeout <= 0 {
		timeout = creationStatusPollTimeout
	}
	target := filepath.Clean(localPath)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !c.repositoryBusy(target) {
			return
		}
		timer := time.NewTimer(repositorySettleInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// repositoryBusy reports whether the working copy at target is mid-operation.
// A repository the ViewModel does not know yet counts as busy: right after
// creation it has not necessarily appeared in a projection, and treating that
// gap as "done" would reintroduce the early close.
func (c *Controller) repositoryBusy(target string) bool {
	for _, repo := range c.cfg.ViewModel().Repos {
		if filepath.Clean(repo.LocalPath) != target {
			continue
		}
		return repo.ShowsBusy()
	}
	return true
}

func (c *Controller) awaitAttachmentOutcome(ctx context.Context, serverID, repoID, displayName, operationID string) bool {
	interval, timeout := c.cfg.CreationStatusPollInterval, c.cfg.CreationStatusPollTimeout
	if interval <= 0 {
		interval = creationStatusPollInterval
	}
	if timeout <= 0 {
		timeout = creationStatusPollTimeout
	}
	deadline := time.Now().Add(timeout)
	delay := interval
	var lastStatusError error
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			body := displayName + c.uiText("feedback.checkoutUnconfirmed", " — nie udało się potwierdzić pierwszego checkoutu ") + operationID
			if lastStatusError != nil {
				body += ": " + lastStatusError.Error()
			}
			c.notify(ctx, platform.Notification{ID: "repository-attach." + repoID, Group: "repository-attach." + repoID, Title: c.uiText("feedback.n081", "Status połączenia repozytorium jest nieznany"), Body: body, Urgency: platform.UrgencyCritical})
			return false
		}
		if delay > remaining {
			delay = remaining
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return false
		case <-timer.C:
		}
		state, lastError, err := c.cfg.RepositoryAttacher.AttachmentStatus(ctx, operationID)
		if err != nil {
			if ctx.Err() != nil {
				return false
			}
			lastStatusError = err
			delay *= 2
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			continue
		}
		lastStatusError = nil
		delay = interval
		switch state {
		case "error":
			c.clearPendingAttachment(serverID, repoID, operationID)
			body := displayName
			if strings.TrimSpace(lastError) != "" {
				body += " — " + lastError
			}
			c.notify(ctx, platform.Notification{ID: "repository-attach." + repoID, Group: "repository-attach." + repoID, Title: c.uiText("feedback.n082", "Pierwszy checkout nie powiódł się"), Body: body, Urgency: platform.UrgencyCritical})
			return false
		case "attached":
			c.notify(ctx, platform.Notification{ID: "repository-attach." + repoID, Group: "repository-attach." + repoID, Title: c.uiText("feedback.n083", "Repozytorium połączone"), Body: displayName, Urgency: platform.UrgencyNormal})
			if c.cfg.Refresh != nil {
				c.cfg.Refresh()
			}
			return true
		}
	}
}

// creationStatus reads the lifecycle state and, from a creator that measures
// it, the initial publication's progress - one daemon request either way.
func (c *Controller) creationStatus(ctx context.Context, operationID string) (string, string, *platform.ProgressMeasure, error) {
	if reader, ok := c.cfg.RepositoryCreator.(CreationFaultReader); ok {
		state, key, detail, progress, err := reader.CreationFault(ctx, operationID)
		if key != "" {
			detail = c.messageLabel("", key, nil) + "\n\n" + detail
		}
		return state, detail, progress, err
	}
	if reader, ok := c.cfg.RepositoryCreator.(CreationProgressReader); ok {
		return reader.CreationProgress(ctx, operationID)
	}
	state, lastError, err := c.cfg.RepositoryCreator.CreationStatus(ctx, operationID)
	return state, lastError, nil, err
}

// awaitCreationOutcome polls the daemon for the real outcome of a
// repository creation after the optimistic "started" toast, since
// provisioning (storage preflight, repository creation, initial commit) all
// run asynchronously in the daemon and would otherwise fail silently.
func (c *Controller) awaitCreationOutcome(ctx context.Context, serverID, displayName, operationID string, onProgress func(platform.ProgressMeasure)) {
	interval, timeout := c.cfg.CreationStatusPollInterval, c.cfg.CreationStatusPollTimeout
	if interval <= 0 {
		interval = creationStatusPollInterval
	}
	if timeout <= 0 {
		timeout = creationStatusPollTimeout
	}
	deadline := time.Now().Add(timeout)
	pollCtx, cancelPoll := context.WithDeadline(ctx, deadline)
	defer cancelPoll()
	delay := interval
	var lastStatusError error
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			body := displayName + c.uiText("feedback.resultUnconfirmed", " — nie udało się potwierdzić końcowego wyniku operacji ") + operationID
			if lastStatusError != nil {
				body += ": " + lastStatusError.Error()
			}
			c.notify(ctx, platform.Notification{
				ID: "repository-create." + serverID, Group: "repository-create." + serverID,
				Title: c.uiText("feedback.n084", "Status tworzenia repozytorium jest nieznany"), Body: body,
				Urgency: platform.UrgencyCritical,
			})
			return
		}
		if delay > remaining {
			delay = remaining
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-timer.C:
		}
		state, lastError, progress, err := c.creationStatus(pollCtx, operationID)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			lastStatusError = err
			delay *= 2
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			continue
		}
		lastStatusError = nil
		delay = interval
		if progress != nil && onProgress != nil {
			onProgress(*progress)
		}
		switch state {
		case "error":
			body := displayName
			if strings.TrimSpace(lastError) != "" {
				body = displayName + " — " + lastError
			}
			c.notify(ctx, platform.Notification{ID: "repository-create." + serverID, Group: "repository-create." + serverID, Title: c.uiText("feedback.n085", "Nie udało się utworzyć repozytorium"), Body: body, Urgency: platform.UrgencyCritical})
			return
		case "repository_created":
			if strings.TrimSpace(lastError) != "" {
				c.notify(ctx, platform.Notification{
					ID: "repository-create." + serverID, Group: "repository-create." + serverID,
					Title:   c.uiText("feedback.n086", "Nie udało się dokończyć tworzenia repozytorium"),
					Body:    displayName + " — " + lastError + c.uiText("feedback.retryCreated", ". Ponowienie użyje już utworzonego repozytorium."),
					Urgency: platform.UrgencyCritical,
				})
				return
			}
		case "attached":
			c.notify(ctx, platform.Notification{ID: "repository-create." + serverID, Group: "repository-create." + serverID, Title: c.uiText("feedback.n087", "Repozytorium utworzone"), Body: displayName, Urgency: platform.UrgencyNormal})
			return
		}
	}
}

func (c *Controller) repositoryCreationFailure(ctx context.Context, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	c.notify(ctx, platform.Notification{ID: "repository-create", Group: "repository-create", Title: c.uiText("feedback.n088", "Nie można utworzyć repozytorium"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
}

func (c *Controller) startUpdate(ctx context.Context, apply bool) {
	if c.cfg.Updater == nil || c.cfg.Prompter == nil || !c.beginOperation("update") {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation("update")
		plan, err := c.updatePlanWhenDownloaded(ctx)
		if err != nil {
			c.updateFailure(ctx, c.uiText("update.planFailed", "Nie można przygotować planu aktualizacji"), err)
			return
		}
		text := updatePlanText(plan)
		args := updatePlanPresentation(plan)
		if !apply {
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "details.update", PresentationArgs: args, Title: "Plan aktualizacji FileES", Text: text})
			return
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{
			PresentationKey: "details.updateApply", PresentationArgs: args,
			Title: "Aktualizacja FileES", Text: text + "\n\nZaktualizować i uruchomić FileES ponownie?",
			ConfirmText: "Zaktualizuj", CancelText: "Anuluj",
		})
		if err != nil {
			c.updateFailure(ctx, c.uiText("update.confirmFailed", "Nie można wyświetlić potwierdzenia"), err)
			return
		}
		if !confirmed {
			return
		}
		actionID := c.startProjectedAction(app.PendingAction{Kind: "update_apply", Label: c.uiText("details.updateApply.title", "Aktualizacja FileES")})
		defer c.finishProjectedAction(actionID)
		// Start the transfer budget only after the user's confirmation. Other
		// IPC commands retain their short deadlines.
		applyCtx, cancelApply := context.WithTimeout(ctx, 30*time.Minute)
		result, err := c.cfg.Updater.UpdateApply(applyCtx)
		cancelApply()
		if err != nil {
			var networkError net.Error
			if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkError) {
				c.updateFailure(ctx, c.uiText("update.unconfirmed", "Nie potwierdzono wyniku aktualizacji. Instalacja może nadal trwać; sprawdź stan przed ponowieniem."), err)
				return
			}
			c.updateFailure(ctx, c.uiText("update.failed", "Aktualizacja nie powiodła się"), err)
			return
		}
		c.notify(ctx, platform.Notification{ID: "update", Group: "update", Title: c.uiText("feedback.n089", "FileES zaktualizowano do wersji ") + result.InstalledVersion, Urgency: platform.UrgencyNormal})
		if result.RestartRequired && c.cfg.Restart != nil {
			if c.cfg.PrepareRestart != nil {
				c.cfg.PrepareRestart()
			}
			if c.cfg.Stack != nil {
				if err := c.cfg.Stack.RestartFileES(ctx); err != nil {
					if c.cfg.AbortRestart != nil {
						c.cfg.AbortRestart()
					}
					c.updateFailure(ctx, c.uiText("update.restartFailed", "Aktualizacja została zainstalowana, ale restart FileES nie powiódł się"), err)
					return
				}
			}
			c.cfg.Restart()
		}
	}()
}

// How often a plan is asked for again while the release downloads, and for
// how long; a variable so tests need not wait seconds.
var updateDownloadPoll = 3 * time.Second

const updateDownloadWait = 30 * time.Minute

// updatePlanWhenDownloaded asks for the plan and, while the daemon is still
// fetching the release in the background (UPDATE-1004), says so and waits for
// it instead of failing. Owner's station, 2026-09-25: the plan fetched the
// whole bundle inside one call and ended in "context deadline exceeded" on a
// slow link.
func (c *Controller) updatePlanWhenDownloaded(ctx context.Context) (*UpdatePlan, error) {
	// Present the wait before the first plan call: even a cached download may
	// need slow signature/file checks before the confirmation can be shown.
	actionID := c.startProjectedAction(app.PendingAction{Kind: "update_apply", Label: c.uiText("update.preparingLabel", "Przygotowywanie aktualizacji…")})
	announced := false
	defer func() { c.finishProjectedAction(actionID) }()
	deadline := time.Now().Add(updateDownloadWait)
	for {
		planCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		plan, err := c.cfg.Updater.UpdatePlan(planCtx)
		cancel()
		if !updateStillDownloading(err) || time.Now().After(deadline) {
			return plan, err
		}
		if !announced {
			announced = true
			c.finishProjectedAction(actionID)
			actionID = c.startProjectedAction(app.PendingAction{Kind: "update_apply", Label: c.uiText("update.downloadingLabel", "Pobieranie aktualizacji")})
			c.notify(ctx, platform.Notification{ID: "update", Group: "update",
				Title: c.uiText("update.downloadingTitle", "Pobieram aktualizację"),
				Body:  c.uiText("update.downloadingBody", "Postęp widać w oknie wersji. Zapytam o instalację, gdy pobieranie się skończy."), Urgency: platform.UrgencyLow})
		}
		if c.cfg.Refresh != nil {
			c.cfg.Refresh() // the version window shows the progress from the status
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(updateDownloadPoll):
		}
	}
}

func updateStillDownloading(err error) bool {
	var presented presentationError
	if !errors.As(err, &presented) {
		return false
	}
	code, _, _, _ := presented.PresentationError()
	return code == "UPDATE-1004"
}

func updatePlanPresentation(plan *UpdatePlan) map[string]string {
	if plan == nil {
		return map[string]string{"missing": "true"}
	}
	args := map[string]string{"current": plan.CurrentVersion, "available": plan.AvailableVersion, "release": plan.ReleaseID, "restart": strconv.FormatBool(plan.RestartRequired)}
	var lines []string
	for _, change := range plan.Changes {
		line := "• " + strings.ToUpper(change.Action) + "  " + change.Path
		if change.Detail != "" {
			line += " — " + change.Detail
		}
		lines = append(lines, line)
	}
	args["changes"] = strings.Join(lines, "\n")
	return args
}

func updatePlanText(plan *UpdatePlan) string {
	if plan == nil {
		return "Daemon nie zwrócił planu aktualizacji."
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Wersja: %s → %s\n", plan.CurrentVersion, plan.AvailableVersion)
	if plan.ReleaseID != "" {
		fmt.Fprintf(&text, "Wydanie: %s\n", plan.ReleaseID)
	}
	if len(plan.Changes) == 0 {
		text.WriteString("\nBrak zmian plików.")
	} else {
		text.WriteString("\nZmiany:\n")
		for _, change := range plan.Changes {
			fmt.Fprintf(&text, "• %s  %s", strings.ToUpper(change.Action), change.Path)
			if change.Detail != "" {
				fmt.Fprintf(&text, " — %s", change.Detail)
			}
			text.WriteByte('\n')
		}
	}
	if plan.RestartRequired {
		text.WriteString("\nPo instalacji wymagane jest ponowne uruchomienie FileES.")
	}
	return strings.TrimSpace(text.String())
}

func (c *Controller) updateFailure(ctx context.Context, title string, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	c.notify(ctx, platform.Notification{ID: "update", Group: "update", Title: title, Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
}

func (c *Controller) startServerInfo(ctx context.Context, serverID string) {
	if c.cfg.Prompter == nil || serverID == "" {
		return
	}
	for _, server := range c.cfg.ViewModel().Servers {
		if server.ID != serverID {
			continue
		}
		address := server.Address
		if address == "" {
			address = "brak danych"
		}
		clientID := server.ClientID
		if clientID == "" {
			clientID = "brak danych"
		}
		creation := "niedozwolone"
		if server.CanOfferRepositoryCreation() {
			creation = "dozwolone"
		}
		text := fmt.Sprintf("Alias: %s\nAdres serwera: %s\nPort SSH: %d\nID klienta: %s\nTryb klienta: %s\nTworzenie repozytoriów: %s", server.ID, address, server.SSHPort, clientID, clientRoleDescription(server.ClientRole), creation)
		c.tasks.Add(1)
		go func() {
			defer c.tasks.Done()
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "details.server", PresentationArgs: map[string]string{"name": server.ID, "address": server.Address, "port": strconv.Itoa(server.SSHPort), "client": server.ClientID, "role": server.ClientRole, "creation": strconv.FormatBool(server.CanOfferRepositoryCreation())}, Title: "Serwer FileES — " + server.ID, Text: text})
		}()
		return
	}
}

func clientRoleDescription(role string) string {
	if role == "ro" {
		return "tylko odczyt"
	}
	return "pełny"
}

func (c *Controller) startActivation(ctx context.Context) {
	if c.cfg.Prompter == nil || c.cfg.Activator == nil || !c.beginOperation("activate") {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation("activate")
		pending, err := c.cfg.Activator.Pending(ctx)
		if err != nil {
			c.activationFailure(ctx, err)
			return
		}
		for _, target := range pending {
			resume, confirmErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "confirm.resumeActivation", PresentationArgs: map[string]string{"address": target.Address},
				Title:       "Niedokończona aktywacja FileES",
				Text:        "Znaleziono niedokończoną aktywację serwera " + target.Address + ". Wznów ją bez ponownego wklejania zaproszenia?",
				ConfirmText: "Wznów", CancelText: "Inne zaproszenie",
			})
			if confirmErr != nil {
				c.activationFailure(ctx, confirmErr)
				return
			}
			if !resume {
				continue
			}
			result, err := c.cfg.Activator.Resume(ctx, target)
			if err != nil {
				// A reconnect succeeds when the OTP was already consumed. If the
				// previous GUI stopped earlier, the same durable attempt still
				// needs its OTP and can finish without importing the invitation.
				var ok bool
				result, ok = c.finishActivationWithOTP(ctx, target)
				if !ok {
					return
				}
			}
			c.activationComplete(ctx, target, result)
			return
		}
		invitation, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.invitation", Title: "Aktywacja FileES", Text: "Wklej zaproszenie FileES otrzymane e-mailem:", Placeholder: "filees-invite:v1:…", Secret: true})
		if err != nil || invitation.Cancelled || invitation.Value == "" {
			c.activationFailure(ctx, err)
			return
		}
		target, err := c.cfg.Activator.Begin(ctx, invitation.Value)
		if err != nil {
			c.activationFailure(ctx, err)
			return
		}
		result, ok := c.finishActivationWithOTP(ctx, target)
		if !ok {
			return
		}
		c.activationComplete(ctx, target, result)
	}()
}

func (c *Controller) finishActivationWithOTP(ctx context.Context, target ActivationTarget) (ActivationResult, bool) {
	otp, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.activationOTP", Title: "Aktywacja FileES", Text: "Wprowadź kod OTP otrzymany e-mailem:", Secret: true})
	if err != nil || otp.Cancelled || otp.Value == "" {
		c.activationFailure(ctx, err)
		return ActivationResult{}, false
	}
	secret := []byte(otp.Value)
	defer clear(secret)
	result, err := c.cfg.Activator.Finish(ctx, target, secret)
	if err != nil {
		c.activationFailure(ctx, err)
		return ActivationResult{}, false
	}
	return result, true
}

func (c *Controller) activationComplete(ctx context.Context, target ActivationTarget, result ActivationResult) {
	if strings.TrimSpace(result.RealmAlias) != "" {
		if c.cfg.Prompter != nil {
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "result.joinedRealm", PresentationArgs: map[string]string{"realm": result.RealmAlias}, Title: "Komputer dołączony do strefy", Text: "Ten komputer został przypisany do strefy „" + result.RealmAlias + "”."})
		}
		c.offerLocalPinSetup(ctx)
		c.notify(ctx, platform.Notification{ID: "activation", Group: "activation", Title: c.uiText("feedback.n092", "Klient FileES aktywowany na serwerze"), Body: target.Address + "\n" + result.RealmAlias, Urgency: platform.UrgencyNormal})
		return
	}
	aliasPending := c.cfg.RealmAliases != nil && !c.claimRealmAlias(ctx, target.ServerID)
	if aliasPending {
		// Activation itself has already completed.  An alias is required
		// before some collaboration actions, but an interrupted alias claim
		// must never make a successfully activated client appear to vanish.
		c.notify(ctx, platform.Notification{ID: "realm_alias." + target.ServerID, Group: "realm_alias." + target.ServerID, Title: c.uiText("feedback.n090", "Klient aktywowany — alias wymaga ustawienia"), Body: c.uiText("feedback.n091", "Ustaw stały alias z menu serwera, zanim użyjesz blokad lub współdzielonych operacji."), Urgency: platform.UrgencyNormal})
		if c.cfg.Prompter != nil {
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "result.activated", PresentationArgs: map[string]string{"address": target.Address}, Title: "Klient FileES aktywowany", Text: "Połączenie z serwerem " + target.Address + " jest aktywne. Alias nie został jeszcze potwierdzony — ustaw go ponownie z menu serwera przed użyciem blokad lub operacji współdzielonych."})
		}
	}
	c.offerLocalPinSetup(ctx)
	body := target.Address
	if aliasPending {
		body += c.uiText("feedback.activationAlias", "\nAktywacja zakończona; alias wymaga ustawienia.")
	}
	c.notify(ctx, platform.Notification{ID: "activation", Group: "activation", Title: c.uiText("feedback.n092", "Klient FileES aktywowany na serwerze"), Body: body, Urgency: platform.UrgencyNormal})
}

func (c *Controller) startRealmAlias(ctx context.Context, serverID string) {
	if serverID == "" || c.cfg.Prompter == nil || c.cfg.RealmAliases == nil || !c.beginOperation("realm-alias:"+serverID) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation("realm-alias:" + serverID)
		vm := c.cfg.ViewModel()
		for _, server := range vm.Servers {
			if server.ID == serverID && server.NeedsRealmAliasClaim() {
				c.claimRealmAlias(ctx, serverID)
				return
			}
		}
	}()
}

func (c *Controller) claimRealmAlias(ctx context.Context, serverID string) bool {
	if c.cfg.Prompter == nil || c.cfg.RealmAliases == nil {
		return false
	}
	for {
		alias, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.alias",
			Title: "Alias FileES", Text: "Wybierz stały alias widoczny przy blokadach i przyszłych operacjach między użytkownikami.", Placeholder: "np. jan-k",
		})
		if err != nil || alias.Cancelled || strings.TrimSpace(alias.Value) == "" {
			return false
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "confirm.claimAlias", PresentationArgs: map[string]string{"alias": alias.Value},
			Title: "Potwierdź stały alias", Text: "Alias „" + alias.Value + "” zostanie przypisany do tej strefy na stałe. Nie można go później zmienić.", ConfirmText: "Ustaw alias", CancelText: "Anuluj",
		})
		if err != nil || !confirmed {
			return false
		}
		if err := c.cfg.RealmAliases.ClaimAlias(ctx, serverID, alias.Value); err == nil {
			if c.cfg.Refresh != nil {
				c.cfg.Refresh()
			}
			return true
		}
		retry, retryErr := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "confirm.retryAlias",
			Title: "Alias nie został potwierdzony", Text: "Serwer nie potwierdził ustawienia aliasu. Wprowadź alias ponownie; ten sam alias można bezpiecznie ponowić po przerwanym połączeniu.", ConfirmText: "Wprowadź ponownie", CancelText: "Później",
		})
		if retryErr != nil || !retry {
			c.notify(ctx, platform.Notification{ID: "realm_alias." + serverID, Group: "realm_alias." + serverID, Title: c.uiText("feedback.n093", "Alias nie został ustawiony"), Body: c.uiText("feedback.n094", "Klient pozostaje aktywny. Ustaw stały alias z menu serwera przed operacjami współdzielonymi."), Urgency: platform.UrgencyNormal})
			return false
		}
	}
}

// offerLocalPinSetup prompts for a local PIN once, right after a successful
// activation, if none is configured yet. Best-effort and silent on
// cancel/failure - skipping here does not block activation from
// succeeding; the mandatory PIN gate at mobile-pairing launch time offers
// setup again if the user skipped it here.
func (c *Controller) offerLocalPinSetup(ctx context.Context) {
	if c.cfg.PinStore == nil || c.cfg.Prompter == nil {
		return
	}
	if configured, err := c.cfg.PinStore.IsConfigured(); err != nil || configured {
		return
	}
	prompted, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.pin", Title: "Aktywacja FileES", Text: "Ustaw PIN do generowania kodu parowania telefonu (opcjonalnie):", Secret: true})
	if err != nil || prompted.Cancelled || prompted.Value == "" {
		return
	}
	pin := []byte(prompted.Value)
	defer clear(pin)
	_ = c.cfg.PinStore.Setup(pin)
}

// activationFailure renders through actionErrorBody, not err.Error(). A
// structured IPC error stringifies as "[ACTIVATION-1001] activation.begin_failed",
// so this path was showing wire identifiers and skipping both the catalogue
// sentence and the reason the daemon sends.
// startDemoActivation activates the compiled-in demo server: the only thing
// asked is where to mail the OTP, and from there it is the ordinary OTP step.
func (c *Controller) startDemoActivation(ctx context.Context) {
	demo, ok := c.cfg.Activator.(DemoActivator)
	if c.cfg.Prompter == nil || !ok || !c.beginOperation("activate") {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation("activate")
		email, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{PresentationKey: "input.demoEmail", Title: "Serwer demonstracyjny FileES", Text: "Podaj adres e-mail, na który wyślemy kod OTP. Konto na serwerze demonstracyjnym działa przez ograniczony czas, a potem jest usuwane razem z danymi.", Placeholder: "adres@example.com"})
		if err != nil || email.Cancelled || strings.TrimSpace(email.Value) == "" {
			c.activationFailure(ctx, err)
			return
		}
		target, refusal, err := demo.BeginDemo(ctx, strings.TrimSpace(email.Value))
		if err != nil {
			c.activationFailure(ctx, err)
			return
		}
		if refusal.Code != "" {
			c.demoRefused(ctx, refusal)
			return
		}
		result, ok := c.finishActivationWithOTP(ctx, target)
		if !ok {
			return
		}
		c.activationComplete(ctx, target, result)
	}()
}

// demoRefused says why the demo server sent no OTP and, unless the refusal is
// final, when to try again.
func (c *Controller) demoRefused(ctx context.Context, refusal DemoRefusal) {
	minutes := strconv.Itoa(refusal.RetryAfterMinutes)
	key, text := "info.demoRefused.used", "Ta instalacja FileES już korzystała z serwera demonstracyjnego."
	switch refusal.Code {
	case "demo_capacity":
		key, text = "info.demoRefused.capacity", "Serwer demonstracyjny jest teraz pełny. Spróbuj ponownie za "+minutes+" min."
	case "demo_address_cooling_down":
		key, text = "info.demoRefused.address", "Z tej sieci niedawno korzystano z serwera demonstracyjnego. Spróbuj ponownie za "+minutes+" min."
	case "demo_request_pending":
		key, text = "info.demoRefused.pending", "Prośba o aktywację już czeka na kod OTP. Sprawdź pocztę albo spróbuj ponownie za "+minutes+" min."
	}
	_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: key, PresentationArgs: map[string]string{"minutes": minutes}, Title: "Serwer demonstracyjny FileES", Text: text})
}

func (c *Controller) activationFailure(ctx context.Context, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	c.notify(ctx, platform.Notification{ID: "activation", Group: "activation", Title: c.uiText("feedback.n095", "Aktywacja FileES nie powiodła się"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
	if c.cfg.Prompter != nil {
		_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.activationFailed", PresentationArgs: map[string]string{"body": c.actionErrorBody(err)}, Title: "Aktywacja FileES nie powiodła się", Text: c.actionErrorBody(err)})
	}
}

func (c *Controller) startPublish(ctx context.Context, repoID string) {
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		c.handlePublish(ctx, repoID)
	}()
}

func (c *Controller) handlePublish(ctx context.Context, repoID string) {
	if !c.beginOperation("shout-editor") {
		return
	}
	defer c.endOperation("shout-editor")
	if c.cfg.Shouts == nil || c.cfg.Prompter == nil {
		return
	}
	vm := c.cfg.ViewModel()
	if !vm.Connected || vm.Stale || !vm.CanPublish() {
		return
	}
	draftCtx, finish, err := c.cfg.Shouts.BeginDraft(ctx, repoID)
	if err != nil {
		c.reportActionError(ctx, "shout", c.uiText("error.publish", "Nie udało się opublikować wydania"), c.actionErrorBody(err))
		return
	}
	defer finish()
	if c.cfg.Refresh != nil {
		c.cfg.Refresh()
	}
	result, err := c.cfg.Prompter.PromptText(draftCtx, platform.PromptTextRequest{
		PresentationKey: "form.publish",
		Title:           "Opublikuj wydanie",
		Text:            "Komentarz wydania (widoczny dla zespołu po aktualizacji):",
		Placeholder:     "np. materiały na jutrzejsze spotkanie",
	})
	if err != nil || result.Cancelled {
		cause := context.Cause(draftCtx)
		finish()
		if c.cfg.Refresh != nil {
			c.cfg.Refresh()
		}
		if cause != nil && ctx.Err() == nil {
			c.reportActionError(ctx, "shout", c.uiText("error.publish", "Nie udało się opublikować wydania"), c.actionErrorBody(cause))
		}
		return
	}
	rev, err := c.cfg.Shouts.Publish(draftCtx, repoID, result.Value)
	finish()
	if c.cfg.Refresh != nil {
		c.cfg.Refresh()
	}
	if err != nil {
		title, body, infoOnly := c.publishPresentation(err, c.uiText)
		if infoOnly {
			c.notify(ctx, platform.Notification{ID: "shout", Group: "shout", Title: title, Body: body, Urgency: platform.UrgencyNormal})
			_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{Title: title, Text: body})
			return
		}
		c.reportActionError(ctx, "shout", title, body)
		return
	}
	title := c.uiText("feedback.publishedTitle", "Wydanie opublikowane")
	body := fmt.Sprintf(c.uiText("feedback.publishedBody", "Zmiany zapisano jako rewizję r%d. Zespół zobaczy komentarz po aktualizacji."), rev)
	c.notify(ctx, platform.Notification{ID: "shout", Group: "shout", Title: title, Body: body, Urgency: platform.UrgencyNormal})
	_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "result.published", PresentationArgs: map[string]string{"revision": fmt.Sprint(rev)}, Title: title, Text: body})
	if c.cfg.Refresh != nil {
		c.cfg.Refresh()
	}
}

func (c *Controller) startAckNotice(ctx context.Context, noticeID string) {
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		if c.cfg.Notices == nil || noticeID == "" {
			return
		}
		if err := c.cfg.Notices.AckNotice(ctx, noticeID); err != nil {
			c.reportActionError(ctx, "shout", c.uiText("feedback.n130", "Nie udało się potwierdzić wydania"), err.Error())
			return
		}
		if c.cfg.Refresh != nil {
			c.cfg.Refresh()
		}
	}()
}

func (c *Controller) startOpenFolder(ctx context.Context, repoID string) {
	key := "open:" + repoID
	if repoID == "" || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		c.handleOpenFolder(ctx, repoID)
	}()
}

func (c *Controller) startLockUnlock(ctx context.Context, repoID string, lock bool, actionID string) {
	key := "mutate:" + repoID
	if repoID == "" || !c.beginOperation(key) {
		c.finishProjectedAction(actionID)
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		if c.handleLockUnlock(ctx, repoID, lock) {
			c.awaitProjectedAction(actionID)
		} else {
			c.finishProjectedAction(actionID)
		}
	}()
}

func (c *Controller) startReservations(ctx context.Context) {
	if c.cfg.Reservations == nil || c.cfg.ReservationBrowser == nil || c.cfg.Prompter == nil || !c.beginOperation("reservations") {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation("reservations")
		c.handleReservations(ctx)
	}()
}

func (c *Controller) startReservationRelease(ctx context.Context, reservationID, actionID string) {
	if strings.TrimSpace(reservationID) == "" || c.cfg.Reservations == nil || c.cfg.Prompter == nil || !c.beginOperation("release-reservation:"+reservationID) {
		c.finishProjectedAction(actionID)
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation("release-reservation:" + reservationID)
		if c.handleReservationRelease(ctx, reservationID) {
			c.awaitProjectedAction(actionID)
		} else {
			c.finishProjectedAction(actionID)
		}
	}()
}

func (c *Controller) handleReservationRelease(ctx context.Context, reservationID string) bool {
	vm := c.cfg.ViewModel()
	reservation, ok := findReservation(vm, reservationID)
	if !ok || !reservation.CanRelease || !vm.CanReleaseReservations() || !viewHasServer(vm, reservation.ServerID) {
		return false
	}

	server, ok := findServer(vm, reservation.ServerID)
	if !ok {
		return false
	}
	risk := reservation.LocalChanges || reservation.ActivePassport
	presentationKey := "confirm.release"
	if risk {
		presentationKey = "confirm.releaseRisk"
	}
	text := fmt.Sprintf("%s\nKopia robocza: %s\n\nPo zwolnieniu inne osoby będą mogły zablokować i edytować ten plik.", reservationDisplayPath(reservation.WorkingCopy, reservation.Path), reservationWorkingCopyAlias(server, reservation))
	if risk {
		text += "\n\nTen folder ma lokalne zmiany lub aktywny paszport edycji. Otwarte programy mogą mieć niezapisane dane; FileES nie bada uchwytów otwartych przez edytory. Kontynuować świadomie?"
	}
	confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: presentationKey, PresentationArgs: map[string]string{"path": reservationDisplayPath(reservation.WorkingCopy, reservation.Path), "copy": reservationWorkingCopyAlias(server, reservation)}, Title: "Zwolnij rezerwację", Text: text, ConfirmText: "Zwolnij", CancelText: "Anuluj"})
	if err != nil || !confirmed || ctx.Err() != nil {
		return false
	}

	// Resolve the opaque row again after the prompt. The ID contains the lock
	// generation, while ExpectedToken remains entirely inside Go and fences
	// the daemon operation against a newer lock on the same path.
	vm = c.cfg.ViewModel()
	reservation, ok = findReservation(vm, reservationID)
	if !ok || !reservation.CanRelease || !vm.CanReleaseReservations() || !viewHasServer(vm, reservation.ServerID) {
		return false
	}
	risk = reservation.LocalChanges || reservation.ActivePassport
	err = c.cfg.Reservations.ReleaseReservation(ctx, app.ReservationReleaseRequest{
		ServerID: reservation.ServerID, RepoID: reservation.RepoID, Path: reservation.Path,
		ExpectedToken: reservation.Token, ConfirmRisk: risk,
	})
	if err != nil {
		if ctx.Err() == nil {
			c.notify(ctx, platform.Notification{ID: "release_reservation." + reservation.ServerID, Group: "release_reservation." + reservation.ServerID, Title: c.uiText("feedback.n096", "Nie można zwolnić rezerwacji"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyNormal})
		}
		return false
	}
	c.notify(ctx, platform.Notification{ID: "release_reservation." + reservation.ServerID, Group: "release_reservation." + reservation.ServerID, Title: c.uiText("feedback.n097", "Zwolniono rezerwację"), Body: reservationDisplayPath(reservation.WorkingCopy, reservation.Path), Urgency: platform.UrgencyLow})
	return true
}

func findReservation(vm app.ViewModel, reservationID string) (app.Reservation, bool) {
	for _, reservation := range vm.Reservations {
		if reservation.ID == reservationID {
			return reservation, true
		}
	}
	return app.Reservation{}, false
}

func (c *Controller) startLockReleaseRequest(ctx context.Context, reservationID string) {
	key := "request-lock-release:" + reservationID
	if strings.TrimSpace(reservationID) == "" || c.cfg.LockReleases == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		reservation, ok := findReservation(vm, reservationID)
		if !ok || reservation.CanRelease || !vm.CanRequestLockRelease() || hasActiveLockReleaseRequest(vm, reservation) {
			return
		}
		owner := strings.TrimSpace(reservation.OwnerLabel)
		if owner == "" {
			owner = "posiadacz blokady"
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "confirm.requestRelease", PresentationArgs: map[string]string{"owner": owner, "path": reservation.Path},
			Title:       "Poproś o zwolnienie blokady",
			Text:        fmt.Sprintf("%s używa pliku %s. Wysłać prośbę o zwolnienie tej blokady?", owner, reservation.Path),
			ConfirmText: "Wyślij prośbę", CancelText: "Anuluj",
		})
		if err != nil || !confirmed || ctx.Err() != nil {
			return
		}
		vm = c.cfg.ViewModel()
		reservation, ok = findReservation(vm, reservationID)
		if !ok || reservation.CanRelease || !vm.CanRequestLockRelease() || hasActiveLockReleaseRequest(vm, reservation) {
			return
		}
		err = c.cfg.LockReleases.RequestLockRelease(ctx, app.LockReleaseCreateRequest{
			ServerID: reservation.ServerID, RepoID: reservation.RepoID, Path: reservation.Path, ObservedLockID: reservation.Token,
		})
		if err != nil {
			c.notify(ctx, platform.Notification{ID: "lock_release.request." + reservation.ID, Group: "lock_release", Title: c.uiText("feedback.n098", "Nie wysłano prośby"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyNormal})
			return
		}
		c.notify(ctx, platform.Notification{ID: "lock_release.request." + reservation.ID, Group: "lock_release", Title: c.uiText("feedback.n099", "Prośba została wysłana"), Body: reservation.Path, Urgency: platform.UrgencyLow})
		if c.cfg.Refresh != nil {
			c.cfg.Refresh()
		}
	}()
}

func (c *Controller) startLockReleaseDecision(ctx context.Context, requestID string, accept bool) {
	key := "decide-lock-release:" + requestID
	if strings.TrimSpace(requestID) == "" || c.cfg.LockReleases == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		request, ok := findLockReleaseRequest(vm, requestID)
		if !ok || request.Role != "holder" || request.State != "pending" || (accept && !vm.CanAcceptLockRelease()) || (!accept && !vm.CanDismissLockRelease()) {
			return
		}
		if accept {
			if c.cfg.Prompter == nil {
				return
			}
			requester := strings.TrimSpace(request.CounterpartyRealmAlias)
			if requester == "" {
				requester = "Druga osoba"
			}
			confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: "confirm.acceptRelease", PresentationArgs: map[string]string{"requester": requester, "path": request.Path},
				Title:       "Zwolnij blokadę",
				Text:        fmt.Sprintf("%s prosi o plik %s. Zwolnić tę blokadę?", requester, request.Path),
				ConfirmText: "Zwolnij", CancelText: "Anuluj",
			})
			if err != nil || !confirmed || ctx.Err() != nil {
				return
			}
			vm = c.cfg.ViewModel()
			request, ok = findLockReleaseRequest(vm, requestID)
			if !ok || request.Role != "holder" || request.State != "pending" || !vm.CanAcceptLockRelease() {
				return
			}
		}
		decision := app.LockReleaseDecisionRequest{ServerID: request.ServerID, RequestID: request.ID}
		var err error
		if accept {
			err = c.cfg.LockReleases.AcceptLockRelease(ctx, decision)
		} else {
			err = c.cfg.LockReleases.DismissLockRelease(ctx, decision)
		}
		if err != nil {
			c.notify(ctx, platform.Notification{ID: "lock_release.decision." + request.ID, Group: "lock_release", Title: c.uiText("feedback.n100", "Nie zapisano odpowiedzi"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyNormal})
			return
		}
		title := c.uiText("feedback.closedRequest", "Prośba została zamknięta")
		if accept {
			title = c.uiText("feedback.releasedLock", "Blokada została zwolniona")
		}
		c.notify(ctx, platform.Notification{ID: "lock_release.decision." + request.ID, Group: "lock_release", Title: title, Body: request.Path, Urgency: platform.UrgencyLow})
		if c.cfg.Refresh != nil {
			c.cfg.Refresh()
		}
	}()
}

func hasActiveLockReleaseRequest(vm app.ViewModel, reservation app.Reservation) bool {
	for _, request := range vm.LockReleaseRequests {
		if request.Role == "requester" && request.ServerID == reservation.ServerID && request.RepoID == reservation.RepoID && request.Path == reservation.Path && request.ObservedLockID == reservation.Token && request.State != "expired" {
			return true
		}
	}
	return false
}

func findLockReleaseRequest(vm app.ViewModel, requestID string) (app.LockReleaseRequest, bool) {
	for _, request := range vm.LockReleaseRequests {
		if request.ID == requestID {
			return request, true
		}
	}
	return app.LockReleaseRequest{}, false
}

func findServer(vm app.ViewModel, serverID string) (app.ServerViewModel, bool) {
	for _, server := range vm.Servers {
		if server.ID == serverID {
			return server, true
		}
	}
	return app.ServerViewModel{}, false
}

func (c *Controller) beginOperation(key string) bool {
	c.operationsMu.Lock()
	defer c.operationsMu.Unlock()
	if _, busy := c.operations[key]; busy {
		return false
	}
	c.operations[key] = struct{}{}
	return true
}

func (c *Controller) endOperation(key string) {
	c.operationsMu.Lock()
	delete(c.operations, key)
	c.operationsMu.Unlock()
}

func (c *Controller) handleOpenFolder(ctx context.Context, repoID string) {
	vm := c.cfg.ViewModel()
	repo, ok := findRepo(vm, repoID)
	if !ok || repo.LocalPath == "" {
		return
	}
	if err := c.cfg.Opener.OpenFolder(ctx, repo.LocalPath); err != nil {
		if ctx.Err() != nil {
			return
		}
		c.notify(ctx, platform.Notification{
			ID:      "open_folder." + repoID,
			Group:   "open_folder." + repoID,
			Title:   c.uiText("feedback.n101", "Błąd otwierania katalogu"),
			Body:    fmt.Sprintf("%s: %v", repo.LocalPath, err),
			Urgency: platform.UrgencyNormal,
		})
	}
}

func (c *Controller) handleLockUnlock(ctx context.Context, repoID string, lock bool) bool {
	vm := c.cfg.ViewModel()
	if !canMutate(vm, lock) {
		return false
	}
	repo, ok := findRepo(vm, repoID)
	if !ok || repo.LocalPath == "" || !repo.CanWrite() {
		return false
	}
	if !lock && repo.ReservationCount == 0 {
		return false
	}

	var opName, pickerTitle, successNoun string
	if lock {
		opName, pickerTitle, successNoun = "lock", c.uiText("picker.lock", "Zablokuj pliki"), c.uiText("picker.locked", "Zablokowano")
	} else {
		opName, pickerTitle, successNoun = "unlock", c.uiText("picker.unlock", "Odblokuj pliki"), c.uiText("picker.unlocked", "Odblokowano")
	}

	result, err := c.cfg.Picker.PickFiles(ctx, platform.PickFilesRequest{
		Title:         pickerTitle,
		Root:          repo.LocalPath,
		InitialDir:    repo.LocalPath,
		AllowMultiple: true,
	})
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		c.notify(ctx, platform.Notification{
			ID:      opName + "." + repoID,
			Group:   opName + "." + repoID,
			Title:   c.uiText("feedback.n102", "Błąd wyboru plików"),
			Body:    err.Error(),
			Urgency: platform.UrgencyNormal,
		})
		return false
	}
	if result.Cancelled || len(result.Paths) == 0 {
		return false
	}

	// Re-check the full mutable state: the daemon or repository configuration
	// may have changed while the native picker was open.
	vm = c.cfg.ViewModel()
	if !canMutate(vm, lock) {
		return false
	}
	currentRepo, ok := findRepo(vm, repoID)
	if !ok || !currentRepo.CanWrite() || currentRepo.LocalPath == "" || filepath.Clean(currentRepo.LocalPath) != filepath.Clean(repo.LocalPath) {
		return false
	}
	paths, err := platform.ValidatePickedPaths(currentRepo.LocalPath, result.Paths)
	if err != nil || len(paths) == 0 {
		if err != nil {
			c.notify(ctx, platform.Notification{
				ID:      opName + "." + repoID,
				Group:   opName + "." + repoID,
				Title:   c.uiText("feedback.n103", "Nieprawidłowy wybór plików"),
				Body:    err.Error(),
				Urgency: platform.UrgencyNormal,
			})
		}
		return false
	}

	var opErr error
	if lock {
		_, opErr = c.cfg.Locker.Lock(ctx, repoID, paths)
	} else {
		_, opErr = c.cfg.Locker.Unlock(ctx, repoID, paths)
	}
	if ctx.Err() != nil {
		return false
	}
	if opErr != nil {
		title, body, urgency := c.operationErrorPresentation(opName, opErr, c.uiText)
		c.notify(ctx, platform.Notification{
			ID:      opName + "." + repoID,
			Group:   opName + "." + repoID,
			Title:   title,
			Body:    body,
			Urgency: urgency,
		})
		return false
	}
	c.notify(ctx, platform.Notification{
		ID:      opName + "." + repoID,
		Group:   opName + "." + repoID,
		Title:   fmt.Sprintf(c.uiText("feedback.fileCount", "%s %d %s"), successNoun, len(paths), c.uiPlural("count.files", len(paths), polishFiles(len(paths)))),
		Body:    lockNotificationPaths(repo.LocalPath, paths),
		Urgency: platform.UrgencyLow,
	})
	return true
}

func lockNotificationPaths(workingCopy string, paths []string) string {
	displayed := make([]string, 0, len(paths))
	for _, path := range paths {
		relative, err := filepath.Rel(filepath.Clean(workingCopy), filepath.Clean(path))
		if err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			displayed = append(displayed, "/"+filepath.ToSlash(relative))
			continue
		}
		displayed = append(displayed, filepath.Base(filepath.Clean(path)))
	}
	return strings.Join(displayed, "\n")
}

type reservationEntry struct {
	serverID         string
	serverName       string
	workingCopyAlias string
	reservation      app.Reservation
}

func (c *Controller) handleReservations(ctx context.Context) {
	for {
		vm := c.cfg.ViewModel()
		if !vm.CanBrowseReservations() {
			return
		}
		entries := make([]reservationEntry, 0)
		for _, server := range vm.Servers {
			reservations, err := c.cfg.Reservations.ListReservations(ctx, server.ID)
			if err != nil {
				if ctx.Err() == nil {
					c.notify(ctx, platform.Notification{ID: "reservations", Group: "reservations", Title: c.uiText("feedback.n104", "Nie można pobrać rezerwacji"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyNormal})
				}
				return
			}
			serverName := server.DisplayName
			if strings.TrimSpace(serverName) == "" {
				serverName = server.ID
			}
			for _, reservation := range reservations {
				entries = append(entries, reservationEntry{serverID: server.ID, serverName: serverName, workingCopyAlias: reservationWorkingCopyAlias(server, reservation), reservation: reservation})
			}
		}
		if len(entries) == 0 {
			return
		}
		rows, byID := reservationRows(entries)
		result, err := c.cfg.ReservationBrowser.ShowReservations(ctx, platform.ReservationDialogRequest{
			Title: "Lista rezerwacji plikowych",
			Text:  "Aktywne blokady plików.",
			Rows:  rows,
		})
		if err != nil || ctx.Err() != nil {
			if err != nil && ctx.Err() == nil {
				c.notify(ctx, platform.Notification{ID: "reservations", Group: "reservations", Title: c.uiText("feedback.n105", "Błąd listy rezerwacji"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyNormal})
			}
			return
		}
		switch result.Action {
		case platform.ReservationDialogClose:
			return
		case platform.ReservationDialogRefresh:
			continue
		case platform.ReservationDialogReleaseAll:
			c.releaseAllReservations(ctx, entries)
			continue
		case platform.ReservationDialogRelease:
			entry, ok := byID[result.RowID]
			if !ok {
				continue
			}
			reservation := entry.reservation
			if !reservation.CanRelease {
				_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.requestRelease", Title: "Poproś o zwolnienie", Text: "Ta blokada należy do innego użytkownika lub jest aktywna na innym urządzeniu. Wysłanie prośby o zwolnienie będzie dostępne w kolejnej wersji."})
				continue
			}
			risk := reservation.LocalChanges || reservation.ActivePassport
			presentationKey := "confirm.release"
			if risk {
				presentationKey = "confirm.releaseRisk"
			}
			text := fmt.Sprintf("%s\nKopia robocza: %s\n\nPo zwolnieniu inne osoby będą mogły zablokować i edytować ten plik.", reservationDisplayPath(reservation.WorkingCopy, reservation.Path), entry.workingCopyAlias)
			if risk {
				text += "\n\nTen folder ma lokalne zmiany lub aktywny paszport edycji. Otwarte programy mogą mieć niezapisane dane; FileES nie bada uchwytów otwartych przez edytory. Kontynuować świadomie?"
			}
			confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: presentationKey, PresentationArgs: map[string]string{"path": reservationDisplayPath(reservation.WorkingCopy, reservation.Path), "copy": entry.workingCopyAlias}, Title: "Zwolnij rezerwację", Text: text, ConfirmText: "Zwolnij", CancelText: "Anuluj"})
			if err != nil || !confirmed || ctx.Err() != nil {
				continue
			}
			vm = c.cfg.ViewModel()
			if !vm.CanReleaseReservations() || !viewHasServer(vm, entry.serverID) {
				return
			}
			err = c.cfg.Reservations.ReleaseReservation(ctx, app.ReservationReleaseRequest{ServerID: entry.serverID, RepoID: reservation.RepoID, Path: reservation.Path, ExpectedToken: reservation.Token, ConfirmRisk: risk})
			if err != nil {
				if ctx.Err() == nil {
					c.notify(ctx, platform.Notification{ID: "release_reservation." + entry.serverID, Group: "release_reservation." + entry.serverID, Title: c.uiText("feedback.n096", "Nie można zwolnić rezerwacji"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyNormal})
				}
				continue
			}
			c.notify(ctx, platform.Notification{ID: "release_reservation." + entry.serverID, Group: "release_reservation." + entry.serverID, Title: c.uiText("feedback.n097", "Zwolniono rezerwację"), Body: reservationDisplayPath(reservation.WorkingCopy, reservation.Path), Urgency: platform.UrgencyLow})
			if c.cfg.Refresh != nil {
				c.cfg.Refresh()
			}
		}
	}
}

func (c *Controller) awaitProjectedAction(actionID string) {
	if actionID != "" && c.cfg.ActionLifecycle != nil {
		c.cfg.ActionLifecycle.AwaitActionProjection(actionID)
		return
	}
	if c.cfg.Refresh != nil {
		c.cfg.Refresh()
	}
}

func (c *Controller) startProjectedAction(action app.PendingAction) string {
	if c.cfg.ActionLifecycle == nil {
		return ""
	}
	action.ID = action.Kind + ":" + strconv.FormatUint(c.actionSeq.Add(1), 10)
	action.StartedAt = time.Now()
	if !c.cfg.ActionLifecycle.StartAction(action) {
		return ""
	}
	return action.ID
}

func (c *Controller) finishProjectedAction(actionID string) {
	if actionID != "" && c.cfg.ActionLifecycle != nil {
		c.cfg.ActionLifecycle.FinishAction(actionID)
	}
}

func (c *Controller) releaseAllReservations(ctx context.Context, entries []reservationEntry) {
	eligible := make([]reservationEntry, 0, len(entries))
	risky := 0
	for _, entry := range entries {
		if !entry.reservation.CanRelease {
			continue
		}
		eligible = append(eligible, entry)
		if entry.reservation.LocalChanges || entry.reservation.ActivePassport {
			risky++
		}
	}
	if len(eligible) == 0 {
		_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{PresentationKey: "info.noReservations", Title: "Brak rezerwacji do zwolnienia", Text: "Nie ma tutaj rezerwacji należących do tego klienta. Dla cudzych blokad przygotowujemy opcję „Poproś o zwolnienie”."})
		return
	}
	presentationKey := "confirm.releaseAll"
	if risky > 0 {
		presentationKey = "confirm.releaseAllRisk"
	}
	text := fmt.Sprintf("Zwolnić wszystkie moje rezerwacje (%d)?\n\nCudze blokady nie zostaną zmienione.", len(eligible))
	if risky > 0 {
		text += fmt.Sprintf("\n\n%d rezerwacji jest powiązanych z lokalnymi zmianami lub aktywnym paszportem edycji. Otwarte programy mogą mieć niezapisane dane.", risky)
	}
	confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: presentationKey, PresentationArgs: map[string]string{"count": strconv.Itoa(len(eligible)), "risky": strconv.Itoa(risky)}, Title: "Zwolnij wszystkie moje rezerwacje", Text: text, ConfirmText: "Zwolnij wszystko", CancelText: "Anuluj"})
	if err != nil || !confirmed || ctx.Err() != nil {
		return
	}
	vm := c.cfg.ViewModel()
	if !vm.CanReleaseReservations() {
		return
	}
	released, failed := 0, 0
	for _, entry := range eligible {
		if !viewHasServer(vm, entry.serverID) {
			failed++
			continue
		}
		reservation := entry.reservation
		risk := reservation.LocalChanges || reservation.ActivePassport
		if err := c.cfg.Reservations.ReleaseReservation(ctx, app.ReservationReleaseRequest{ServerID: entry.serverID, RepoID: reservation.RepoID, Path: reservation.Path, ExpectedToken: reservation.Token, ConfirmRisk: risk}); err != nil {
			failed++
			continue
		}
		released++
	}
	if released > 0 {
		body := fmt.Sprintf(c.uiText("feedback.releasedCount", "Zwolniono %d rezerwacji."), released)
		if failed > 0 {
			body += fmt.Sprintf(c.uiText("feedback.failedCount", " Nie zwolniono: %d."), failed)
		}
		c.notify(ctx, platform.Notification{ID: "release_all_reservations", Group: "release_all_reservations", Title: c.uiText("feedback.n106", "Zwolniono moje rezerwacje"), Body: body, Urgency: platform.UrgencyLow})
		if c.cfg.Refresh != nil {
			c.cfg.Refresh()
		}
		return
	}
	c.notify(ctx, platform.Notification{ID: "release_all_reservations", Group: "release_all_reservations", Title: c.uiText("feedback.n107", "Nie zwolniono rezerwacji"), Body: c.uiText("feedback.n108", "Lista zostanie odświeżona przed następną próbą."), Urgency: platform.UrgencyNormal})
}

func reservationRows(entries []reservationEntry) ([]platform.ReservationDialogRow, map[string]reservationEntry) {
	rows := make([]platform.ReservationDialogRow, 0, len(entries))
	byID := make(map[string]reservationEntry, len(entries))
	for i, entry := range entries {
		reservation := entry.reservation
		id := fmt.Sprintf("reservation-%d", i)
		action := "Zwolnij"
		if !reservation.CanRelease {
			action = "Poproś o zwolnienie (wkrótce)"
		}
		owner := reservation.OwnerLabel
		if owner == "" {
			owner = "właściciel nieustawiony"
		}
		rows = append(rows, platform.ReservationDialogRow{ID: id, Server: entry.serverName, WorkingCopy: entry.workingCopyAlias, Path: reservationDisplayPath(reservation.WorkingCopy, reservation.Path), Owner: owner, CreatedAt: formatReservationTime(reservation.CreatedAt), Action: action})
		byID[id] = entry
	}
	return rows, byID
}

func formatReservationTime(value string) string {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return value
	}
	return parsed.Local().Format("15:04 02-01-2006")
}

func reservationWorkingCopyAlias(server app.ServerViewModel, reservation app.Reservation) string {
	for _, repo := range server.Repos {
		if repo.ID == reservation.RepoID && strings.TrimSpace(repo.DisplayName) != "" {
			return repo.DisplayName
		}
	}
	name := filepath.Base(filepath.Clean(reservation.WorkingCopy))
	if name == "." || name == string(filepath.Separator) || name == "" {
		return "kopia robocza"
	}
	return name
}

func reservationDisplayPath(workingCopy, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return "/"
	}
	if filepath.IsAbs(path) {
		if relative, err := filepath.Rel(filepath.Clean(workingCopy), filepath.Clean(path)); err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			path = relative
		}
	}
	path = filepath.ToSlash(filepath.Clean(filepath.FromSlash(path)))
	path = strings.TrimPrefix(path, "./")
	if path == "." || path == "" || strings.HasPrefix(path, "../") || path == ".." {
		return "/"
	}
	return "/" + strings.TrimPrefix(path, "/")
}

func viewHasServer(vm app.ViewModel, serverID string) bool {
	for _, server := range vm.Servers {
		if server.ID == serverID {
			return true
		}
	}
	return false
}

func canMutate(vm app.ViewModel, lock bool) bool {
	// The caller checks the targeted repository separately; this global gate
	// only represents daemon connectivity and command availability.
	if lock {
		return vm.CanMutateLock()
	}
	return vm.CanMutateUnlock()
}

func fallbackText(_ string, fallback string) string { return fallback }

func (c *Controller) operationErrorPresentation(opName string, err error, texts ...func(string, string) string) (string, string, platform.Urgency) {
	text := fallbackText
	if len(texts) > 0 && texts[0] != nil {
		text = texts[0]
	}
	title := fmt.Sprintf(text("error.operation", "Błąd operacji (%s)"), opName)
	body := err.Error()
	urgency := platform.UrgencyNormal
	var structured presentationError
	if !errors.As(err, &structured) {
		return title, body, urgency
	}
	code, severity, hint, message := structured.PresentationError()
	if code != "" {
		title = fmt.Sprintf(text("error.operationCode", "Błąd operacji (%s) — %s"), opName, code)
	}
	details := structured.PresentationDetails()
	// The arguments travel with the key: the catalogue decides from them
	// whether the reader is told that somebody holds the file, or who holds
	// it and until when.
	body = c.messageLabel(code, message, details)
	// An unrecognised failure must keep its diagnostics. Dropping them here
	// is what turned an unknown key into a generic sentence naming no cause,
	// which is the opposite of the alpha rule: a gap in the dictionary has to
	// be visible and reportable, not smoothed over.
	if detail := strings.TrimSpace(details["detail"]); detail != "" {
		body += "\n\n" + detail
	}
	if label := c.hintLabel(hint); label != "" {
		body += " — " + label
	}
	if severity == "FATAL" || severity == "ERROR" {
		urgency = platform.UrgencyCritical
	}
	return title, body, urgency
}

func (c *Controller) messageLabel(code, messageKey string, details map[string]string) string {
	if c.cfg.DomainText != nil {
		return c.cfg.DomainText(code, messageKey, details)
	}
	// No catalogue was wired: show the identity rather than nothing. Every
	// live composition supplies one; this keeps a bare controller in a test
	// from rendering blanks.
	return diagnosticLabel(code, messageKey)
}

func diagnosticLabel(code, messageKey string) string {
	switch {
	case code != "" && messageKey != "":
		return "[" + code + " " + messageKey + "]"
	case messageKey != "":
		return "[" + messageKey + "]"
	case code != "":
		return "[" + code + "]"
	default:
		return ""
	}
}

func (c *Controller) actionErrorBody(err error) string {
	if err == nil {
		return ""
	}
	var structured presentationError
	if !errors.As(err, &structured) {
		return err.Error()
	}
	code, _, _, key := structured.PresentationError()
	details := structured.PresentationDetails()

	sentence := c.messageLabel(code, key, details)
	// The catalogue sentence names the class of failure, not the instance.
	// The daemon already carries the instance in Details, and dropping it
	// here is what made several failures unreadable: "Pobranie archiwum nie
	// powiodlo sie" said the same thing whether the dispatcher could not be
	// executed, the output file already existed, or the archive was gone.
	//
	// The detail is appended rather than placed inside the sentence: it is
	// raw diagnostic text, frequently English and of unbounded length, so it
	// is shown as diagnostics and never built into translated wording.
	if detail := strings.TrimSpace(details["detail"]); detail != "" {
		return sentence + "\n\n" + detail
	}
	return sentence
}

func (c *Controller) publishPresentation(err error, texts ...func(string, string) string) (title, body string, infoOnly bool) {
	text := fallbackText
	if len(texts) > 0 && texts[0] != nil {
		text = texts[0]
	}
	title = text("error.publish", "Nie udało się opublikować wydania")
	body = c.actionErrorBody(err)
	var structured presentationError
	if !errors.As(err, &structured) {
		return title, body, false
	}
	_, _, _, key := structured.PresentationError()
	switch key {
	case "shout.nothing_to_publish":
		return text("error.noChanges", "Brak zmian do opublikowania"), body, true
	case "shout.invalid_comment":
		return text("error.comment", "Nieprawidłowy komentarz wydania"), body, false
	case "shout.read_only":
		return text("error.readOnly", "Repozytorium jest tylko do odczytu"), body, false
	default:
		return title, body, false
	}
}

// Legacy lifecycle records have only diagnostics. Render the generic key
// and retain that evidence; never guess identity from translated/free text.
func (c *Controller) locateErrorBody(key, detail string) string {
	if key == "" {
		key = "repo.locate_failed"
	}
	body := c.messageLabel("REPO-2010", key, nil)
	if strings.TrimSpace(detail) != "" {
		body += "\n\n" + detail
	}
	return body
}

func (c *Controller) hintLabel(hint string) string {
	if c.cfg.DomainHint == nil {
		return ""
	}
	return c.cfg.DomainHint(hint)
}

func (c *Controller) notify(ctx context.Context, n platform.Notification) {
	if c.cfg.Notifier == nil {
		return
	}
	_ = c.cfg.Notifier.Notify(ctx, n)
}

func (c *Controller) uiText(key, fallback string) string {
	if c.cfg.Text != nil {
		return c.cfg.Text(key, fallback)
	}
	return fallback
}

func (c *Controller) uiPlural(key string, count int, fallback string) string {
	if c.cfg.Plural != nil {
		return c.cfg.Plural(key, count, fallback)
	}
	return fallback
}

// polishFiles is the Polish fallback for count.files.
func polishFiles(n int) string {
	switch {
	case n == 1:
		return "plik"
	case n%10 >= 2 && n%10 <= 4 && (n%100 < 12 || n%100 > 14):
		return "pliki"
	default:
		return "plików"
	}
}

// reportActionError keeps an explicitly initiated foreground workflow from
// degrading into a toast-only failure. The notification remains useful for
// the system history, while ShowInfo guarantees an owned modal explanation
// when the platform provides one.
func (c *Controller) reportActionError(ctx context.Context, group, title, body string) {
	c.notify(ctx, platform.Notification{ID: group, Group: group, Title: title, Body: body, Urgency: platform.UrgencyCritical})
	if c.cfg.Prompter != nil {
		_ = c.cfg.Prompter.ShowInfo(ctx, platform.InfoRequest{Title: title, Text: body})
	}
}

func findRepo(vm app.ViewModel, repoID string) (app.RepoViewModel, bool) {
	for _, r := range vm.Repos {
		if r.ID == repoID {
			return r, true
		}
	}
	return app.RepoViewModel{}, false
}

// startSetEditingPolicy flips one owned repository between plain
// merge-on-commit and edit passports. The confirmation is deliberately blunt
// about consequences on both sides: turning it on marks every file in the
// repository as needing a lock and commits that, and turning it off removes
// those marks again. Neither is a preference toggle - both rewrite versioned
// properties that every other client will see.
func (c *Controller) startSetEditingPolicy(ctx context.Context, serverID, repoID string) {
	key := "editing-policy." + serverID + "." + repoID
	if serverID == "" || repoID == "" || c.cfg.RealmGrants == nil || c.cfg.Prompter == nil || !c.beginOperation(key) {
		return
	}
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer c.endOperation(key)
		vm := c.cfg.ViewModel()
		if !vm.CanSetEditingPolicy() {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n109", "Zasady edycji są niedostępne"), Body: c.uiText("feedback.n110", "Demon FileES nie obsługuje zmiany zasad edycji repozytorium."), Urgency: platform.UrgencyCritical})
			return
		}
		var repo app.RepoViewModel
		found := false
		for _, candidate := range vm.Repos {
			if candidate.ID == repoID && candidate.ServerID == serverID {
				repo, found = candidate, true
				break
			}
		}
		if !found {
			return
		}
		name := repo.DisplayName
		if strings.TrimSpace(name) == "" {
			name = repoID
		}

		title := "Włączyć wypożyczanie plików?"
		presentationKey := "confirm.requireLocks"
		text := "Repozytorium „" + name + "” przejdzie na pracę z wypożyczeniami.\n\n" +
			"Każdy plik zostanie oznaczony jako wymagający wypożyczenia i ta zmiana zostanie opublikowana — zobaczą ją wszystkie komputery podłączone do tego repozytorium. " +
			"Od tej pory pliki będą tylko do odczytu, dopóki ktoś ich nie wypożyczy, a dwie osoby nie zmienią naraz tego samego pliku.\n\n" +
			"Jeżeli masz teraz niezapisane zmiany, zmiana poczeka, aż zostaną opublikowane."
		lockRequired := true
		if repo.RequiresLock() {
			presentationKey = "confirm.freeEditing"
			title = "Wyłączyć wypożyczanie plików?"
			text = "Repozytorium „" + name + "” wróci do pracy bez wypożyczeń.\n\n" +
				"Oznaczenia wymagające wypożyczenia zostaną zdjęte z plików i ta zmiana zostanie opublikowana. " +
				"Pliki znów będą edytowalne od razu, ale dwie osoby będą mogły zmienić ten sam plik równocześnie."
			lockRequired = false
		}
		confirmed, err := c.cfg.Prompter.Confirm(ctx, platform.ConfirmRequest{PresentationKey: presentationKey, PresentationArgs: map[string]string{"name": name}, Title: title, Text: text, ConfirmText: "Zastosuj", CancelText: "Anuluj"})
		if err != nil || !confirmed {
			return
		}
		stored, err := c.cfg.RealmGrants.SetEditingPolicy(ctx, serverID, repoID, lockRequired)
		if err != nil {
			c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n111", "Nie udało się zmienić zasad edycji"), Body: c.actionErrorBody(err), Urgency: platform.UrgencyCritical})
			return
		}
		body := c.uiText("feedback.freeEditing", "Pliki są znów edytowalne bez wypożyczania.")
		if stored {
			body = c.uiText("feedback.reservedEditing", "Pliki wymagają teraz wypożyczenia przed edycją. Zmiana dotrze do pozostałych komputerów przy najbliższym odświeżeniu.")
		}
		c.notify(ctx, platform.Notification{ID: key, Group: key, Title: c.uiText("feedback.n112", "Zasady edycji zostały zmienione"), Body: body, Urgency: platform.UrgencyNormal})
	}()
}

// UnportableRenamer clears one portable-name refusal. Plain strings, no
// contract types: this package stays free of the IPC vocabulary and the
// composition root adapts, the same way every other daemon surface here does.
type UnportableRenamer interface {
	RenameUnportable(ctx context.Context, serverID, repoID, path, newName string) error
}

func (c *Controller) startRenameUnportable(ctx context.Context, serverID, repoID, rel string) {
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		c.handleRenameUnportable(ctx, serverID, repoID, rel)
	}()
}

// handleRenameUnportable asks for a name and applies it.
//
// There is no "understood" button and there will not be one. Acknowledging
// would clear the message while leaving the object outside FileES for good, in
// silence - the failure this gate exists to remove. Cancelling defers: the
// window closes, the condition stays, and it will be offered again.
//
// A cancellation is reported to nobody on purpose. The person just chose it;
// telling them it happened is noise. A refusal by the system is the opposite -
// they did nothing wrong and need to know it is a wait, not a mistake - so it
// arrives as an error with its own text.
func (c *Controller) handleRenameUnportable(ctx context.Context, serverID, repoID, rel string) {
	if c.cfg.UnportableRenamer == nil || c.cfg.Prompter == nil || rel == "" {
		return
	}
	current := rel
	if cut := strings.LastIndexByte(rel, '/'); cut >= 0 {
		current = rel[cut+1:]
	}
	result, err := c.cfg.Prompter.PromptText(ctx, platform.PromptTextRequest{
		PresentationKey: "form.renameUnportable", PresentationArgs: map[string]string{"path": strconv.Quote(rel)},
		Title: "Zmień nazwę, aby objąć obiekt kontrolą",
		Text: fmt.Sprintf("Nie mogę objąć kontrolą FileES obiektu %q, ponieważ tej nazwy nie da się zapisać "+
			"na każdej platformie, z której korzysta ten folder. Podaj nazwę, pod którą mam go przyjąć.", rel),
		Label:   "Nowa nazwa",
		Default: current,
	})
	if err != nil || result.Cancelled {
		return
	}
	newName := strings.TrimSpace(result.Value)
	if newName == "" || newName == current {
		return
	}
	if err := c.cfg.UnportableRenamer.RenameUnportable(ctx, serverID, repoID, rel, newName); err != nil {
		c.reportActionError(ctx, "rename", c.uiText("feedback.n131", "Nie udało się zmienić nazwy"), err.Error())
		return
	}
	if c.cfg.Refresh != nil {
		c.cfg.Refresh()
	}
}
