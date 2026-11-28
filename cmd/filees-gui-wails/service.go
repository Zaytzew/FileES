package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filees/internal/explorermenu"
	guiapp "filees/internal/gui/app"
	"filees/internal/gui/journal"
	"filees/internal/gui/localallocation"
	"filees/internal/gui/platform"
	"filees/internal/gui/projectionmirror"
	"filees/internal/gui/reponames"
	"filees/internal/gui/tray"
	"filees/pkg/clientview"
	contract "filees/pkg/contract/v1"
	"filees/pkg/realmbranding"
)

const (
	snapshotEvent       = "filees:snapshot"
	actionFeedbackEvent = "filees:action-feedback"
)

type snapshotEmitter interface {
	// Emit follows Wails EventManager: true means cancelled, not delivered.
	Emit(name string, data ...any) bool
}

// GUIService is the entire Wails-to-FileES bridge.  It owns no domain state:
// internal/gui/app reconstructs the authoritative presentation from IPC and
// this service only publishes an immutable browser-friendly projection.
type GUIService struct {
	presentationMu       sync.Mutex
	presentationPending  bool
	presentationRevision uint64
	cadence              dashboardCadence // presentationMu; never a daemon or action receipt
	clockEnabled         bool
	clockBase, clockSent *clockProof     // guarded by presentationMu; only exact receipts establish a baseline
	deliveryMeter        *deliveryCounts // guarded by presentationMu; nil during ordinary use
	actionAdmission      sync.RWMutex
	recoveringDisplay    bool
	guiBlobs             guiBlobClient
	presentationLanguage atomic.Pointer[nativeLanguage]
	domainCatalogue      atomic.Pointer[domainCatalogues]
	mu                   sync.RWMutex
	snapshot             Snapshot
	view                 guiapp.ViewModel
	// daemonView is the model as the daemon sent it; view is what this client
	// shows, with the names set on this computer (repo_names.go) laid over it.
	daemonView          guiapp.ViewModel
	repoNames           *reponames.Store
	onRepoRenamed       func(serverID, repoID, name string)
	runner              *guiapp.App
	emitter             snapshotEmitter
	progress            *ProgressService
	actions             chan<- tray.Intent
	explorerFolder      func(context.Context, explorermenu.Request)
	actionSeq           atomic.Uint64
	observer            func(Snapshot)
	branding            realmBrandingClient
	brandingByRealm     map[string]string
	brandingRequested   map[string]bool
	brandingKeyByServer map[string]string
	ctx                 context.Context
	localAllocation     *localallocation.Manager
}

type Snapshot struct {
	connectionEpoch     uint64                            // local delivery lineage, including coalesced reconnects
	QueueScan           *guiapp.QueueScan                 `json:"queue_scan,omitempty"`
	SyncPause           contract.SyncPauseStatus          `json:"sync_pause"`
	MemorySafety        *contract.MemorySafetyStatus      `json:"memory_safety,omitempty"`
	trayCauses          []guiapp.IconCause                // local tray only; no new IPC/frontend contract
	Revision            uint64                            `json:"revision"`
	Connected           bool                              `json:"connected"`
	Stale               bool                              `json:"stale"`
	DaemonState         string                            `json:"daemon_state"`
	UptimeSec           int64                             `json:"uptime_sec"`
	LastRefresh         string                            `json:"last_refresh,omitempty"`
	IconState           string                            `json:"icon_state"`
	Capabilities        []string                          `json:"capabilities"`
	Servers             []ServerProjection                `json:"servers"`
	Repositories        []RepoProjection                  `json:"repositories"`
	Reservations        []ReservationProjection           `json:"reservations"`
	LockReleaseRequests []LockReleaseProjection           `json:"lock_release_requests"`
	Errors              []ErrorProjection                 `json:"errors"`
	Activity            []ActivityProjection              `json:"activity"`
	Journal             []JournalProjection               `json:"journal"`
	PendingActions      []PendingActionProjection         `json:"pending_actions"`
	NextCycleAt         string                            `json:"next_cycle_at,omitempty"`
	CycleRunning        bool                              `json:"cycle_running"`
	Notices             []NoticeProjection                `json:"notices"`
	Detachments         []DetachmentProjection            `json:"detachments"`
	PublicShares        []DashboardPublicShareProjection  `json:"public_shares"`
	PublicSharesKnown   bool                              `json:"public_shares_known"`
	PublicSharesLoading bool                              `json:"public_shares_loading"`
	PublicSharesStale   bool                              `json:"public_shares_stale"`
	Update              *UpdateProjection                 `json:"update,omitempty"`
	ClientVersion       string                            `json:"client_version"`
	Projection          FreshnessProjection               `json:"projection"`
	ReservationStatus   ReservationAvailabilityProjection `json:"reservation_status"`
	// DemoActivationAvailable shows the one-shot demo server button.
	DemoActivationAvailable bool `json:"demo_activation_available"`
}

// FreshnessProjection is the single presentation verdict for the daemon and
// server-view lane. The browser may translate it into copy and colour, but it
// must not reconstruct truth from transport counters or timestamps.
type FreshnessProjection struct {
	State             string `json:"state"`
	ServerName        string `json:"server_name,omitempty"`
	Since             string `json:"since,omitempty"`
	Reason            string `json:"reason,omitempty"`
	AdditionalServers int    `json:"additional_servers,omitempty"`
}

type ServerReferenceProjection struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

// ReservationAvailabilityProjection keeps a partially answered inventory
// honest without forcing the renderer to infer availability from source rows.
type ReservationAvailabilityProjection struct {
	State       string                      `json:"state"`
	Unavailable []ServerReferenceProjection `json:"unavailable"`
	Offline     []ServerReferenceProjection `json:"offline"`
	Stale       []ServerReferenceProjection `json:"stale"`
}

type ServerProjection struct {
	LocalAllocation       *localallocation.Value          `json:"local_allocation,omitempty"`
	StorageCapacity       *contract.StorageCapacityStatus `json:"storage_capacity,omitempty"`
	VirtualFolders        *contract.VirtualFoldersStatus  `json:"virtual_folders,omitempty"`
	RealmID               string                          `json:"-"`
	GUIScope              string                          `json:"gui_scope,omitempty"`
	ID                    string                          `json:"id"`
	DisplayName           string                          `json:"display_name"`
	Address               string                          `json:"address"`
	ClientRole            string                          `json:"client_role"`
	RealmAlias            string                          `json:"realm_alias,omitempty"`
	AccentColor           string                          `json:"accent_color,omitempty"`
	Health                string                          `json:"health"`
	RepositoryCount       int                             `json:"repository_count"`
	RepositoriesReady     bool                            `json:"repositories_ready"`
	PendingRequiredRepos  int                             `json:"pending_required_repos"`
	ReservationCount      int                             `json:"reservation_count"`
	SessionTimeoutMinutes int                             `json:"session_timeout_minutes"`
	// DemoExpiresAt drives the DEMO badge and its countdown; after it passes
	// the card says the demo ended instead of showing an unreachable server.
	DemoExpiresAt string `json:"demo_expires_at,omitempty"`
}

type RepoProjection struct {
	SyncPause  contract.RepoPauseStatus     `json:"sync_pause"`
	CanPause   bool                         `json:"can_pause"`
	Conversion *contract.WCConversionStatus `json:"conversion,omitempty"`
	// Problem names a state the folder window explains (app.FolderProblem
	// kinds); the row only points there.
	Problem                    string `json:"problem,omitempty"`
	CanDetachLocalCopy         bool   `json:"can_detach_local_copy"`
	ID                         string `json:"id"`
	ServerID                   string `json:"server_id"`
	DisplayName                string `json:"display_name"`
	OwnName                    string `json:"own_name,omitempty"`
	LocalPath                  string `json:"local_path,omitempty"`
	URL                        string `json:"url,omitempty"`
	Attached                   bool   `json:"attached"`
	LocalProvisioning          bool   `json:"local_provisioning,omitempty"`
	LocalCopyPresence          string `json:"local_copy_presence,omitempty"`
	LocalCopyKind              string `json:"local_copy_kind,omitempty"`
	LocalCopyWaitingConnection bool   `json:"local_copy_waiting_connection,omitempty"`
	Access                     string `json:"access"`
	Ownership                  string `json:"ownership"`
	AttachmentPolicy           string `json:"attachment_policy"`
	State                      string `json:"state"`
	DisplayState               string `json:"display_state"`
	Connectivity               string `json:"connectivity"`
	LocalRevision              int64  `json:"local_revision"`
	HeadRevision               int64  `json:"head_revision"`
	WorkingCopyBytes           int64  `json:"working_copy_bytes,omitempty"`
	WorkingCopySizeKnown       bool   `json:"working_copy_size_known,omitempty"`
	PendingFiles               int    `json:"pending_files"`
	PendingBytes               int64  `json:"pending_bytes"`
	// Publish* is the publication running now (progress-overlay.js draws the
	// bar from it); all zero when nothing is being sent.
	PublishFilesDone         int                                 `json:"publish_files_done,omitempty"`
	ReconcileProgress        *contract.ReconcileProgress         `json:"reconcile_progress,omitempty"`
	WorkingCopyRecovery      *contract.WorkingCopyRecoveryStatus `json:"working_copy_recovery,omitempty"`
	PublishFilesTotal        int                                 `json:"publish_files_total,omitempty"`
	PublishBytesSent         int64                               `json:"publish_bytes_sent,omitempty"`
	PublishBytesTotal        int64                               `json:"publish_bytes_total,omitempty"`
	IntentResolutionRequired bool                                `json:"intent_resolution_required"`
	CommitRecoveryRequired   bool                                `json:"commit_recovery_required"`
	LastCommitAt             string                              `json:"last_commit_at,omitempty"`
	CanFoldInactive          bool                                `json:"can_fold_inactive"`
	Conflicts                int                                 `json:"conflicts"`
	CaseRenamePending        bool                                `json:"case_rename_pending,omitempty"`
	UnportableNames          []UnportableNameProjection          `json:"unportable_names,omitempty"`
	CurrentOperation         string                              `json:"current_operation,omitempty"`
	ChangeStorm              *contract.ChangeStormStatus         `json:"change_storm,omitempty"`
	ReservationCount         int                                 `json:"reservation_count"`
	CanAttach                bool                                `json:"can_attach"`
	// CanCreateAnchor: the daemon can make this repository's folder an
	// Explorer anchor here (helper present, repository without a copy).
	CanCreateAnchor bool `json:"can_create_anchor,omitempty"`
	// AnchorDamageEntries: entries of this virtual folder whose cloud metadata
	// Windows cannot read. Non-zero offers the repair that asks for
	// administrator rights.
	AnchorDamageEntries int                           `json:"anchor_damage_entries,omitempty"`
	AnchorRuntime       *contract.AnchorRuntimeStatus `json:"anchor_runtime,omitempty"`
	// CanBrowseHead offers "Browse on the server": a repository with no copy
	// yet, or one holding only chosen paths (implementation notes (not distributed)).
	CanBrowseHead  bool `json:"can_browse_head"`
	CanBrowseShelf bool `json:"can_browse_shelf"`
	// Sparse: attached, but only chosen paths are on this computer.
	Sparse              bool            `json:"sparse,omitempty"`
	CanOpen             bool            `json:"can_open"`
	CanLock             bool            `json:"can_lock"`
	CanUnlock           bool            `json:"can_unlock"`
	CanPublish          bool            `json:"can_publish"`
	CanReviewQuarantine bool            `json:"can_review_quarantine"`
	Cycle               CycleProjection `json:"cycle"`
	ServerDeleted       bool            `json:"server_deleted,omitempty"`
	LocalCopyPreserved  bool            `json:"local_copy_preserved,omitempty"`
	LocalCopyStatus     string          `json:"local_copy_status,omitempty"`
	LocalCleanupPending bool            `json:"local_cleanup_pending,omitempty"`
	RetainUntil         string          `json:"retain_until,omitempty"`
	RecoveryOperationID string          `json:"recovery_operation_id,omitempty"`
	RecoveryAvailable   bool            `json:"recovery_available,omitempty"`
	CanDismissRecovery  bool            `json:"can_dismiss_recovery,omitempty"`
	RecoveryPending     bool            `json:"recovery_pending,omitempty"`
	CleanupError        string          `json:"cleanup_error,omitempty"`
	// A deletion stopped on an error resumes from the row: the folder window
	// that offers the same retry is not reachable for a deleted repository,
	// which left such rows with no action at all (seam register A12).
	CanRetryLifecycle bool   `json:"can_retry_lifecycle,omitempty"`
	Purpose           string `json:"purpose,omitempty"`
	ParentRepoID      string `json:"parent_repo_id,omitempty"`
}

// UnportableNameProjection is one object FileES declines to take under
// control. Kind is a stable token and Detail is what that token names; the
// sentence shown to a person is composed in the interface, not carried here.
type UnportableNameProjection struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Detail string `json:"detail,omitempty"`
}

type CycleProjection struct {
	ID         uint64 `json:"cycle_id"`
	Phase      string `json:"phase,omitempty"`
	LastTickAt string `json:"last_tick_at,omitempty"`
	NextTickAt string `json:"next_tick_at,omitempty"`
}

type PendingActionProjection struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	RepoID    string `json:"repo_id,omitempty"`
	ServerID  string `json:"server_id,omitempty"`
	Label     string `json:"label"`
	Phase     string `json:"phase"`
	StartedAt string `json:"started_at"`
}

type ReservationProjection struct {
	ID                   string `json:"id"`
	ServerID             string `json:"server_id"`
	RepoID               string `json:"repo_id"`
	Repository           string `json:"repository"`
	Path                 string `json:"path"`
	OwnerLabel           string `json:"owner_label,omitempty"`
	CreatedAt            string `json:"created_at,omitempty"`
	CanRelease           bool   `json:"can_release"`
	LocalChanges         bool   `json:"local_changes"`
	ActivePassport       bool   `json:"active_passport"`
	LockReleaseRequestID string `json:"lock_release_request_id,omitempty"`
	LockReleaseState     string `json:"lock_release_state,omitempty"`
	CanRequestRelease    bool   `json:"can_request_release"`
}

type LockReleaseProjection struct {
	ID                     string `json:"id"`
	ServerID               string `json:"server_id"`
	RepoID                 string `json:"repo_id"`
	Repository             string `json:"repository"`
	Path                   string `json:"path"`
	Role                   string `json:"role"`
	CounterpartyRealmAlias string `json:"counterparty_realm_alias,omitempty"`
	State                  string `json:"state"`
	CreatedAt              string `json:"created_at"`
	UpdatedAt              string `json:"updated_at"`
	ExpiresAt              string `json:"expires_at"`
	CanDismiss             bool   `json:"can_dismiss"`
	CanAccept              bool   `json:"can_accept"`
}

type ActionRequest struct {
	Kind                 string   `json:"kind"`
	RepoID               string   `json:"repo_id,omitempty"`
	ServerID             string   `json:"server_id,omitempty"`
	ReservationID        string   `json:"reservation_id,omitempty"`
	LockReleaseRequestID string   `json:"lock_release_request_id,omitempty"`
	NoticeID             string   `json:"notice_id,omitempty"`
	ChannelID            string   `json:"channel_id,omitempty"`
	ChannelIDs           []string `json:"channel_ids,omitempty"`
	Path                 string   `json:"path,omitempty"`
}

type ActionAcceptance struct {
	Reason   string `json:"reason,omitempty"`
	Accepted bool   `json:"accepted"`
	Code     string `json:"code,omitempty"`
}

type ActionFeedback struct {
	Level   string `json:"level"`
	Title   string `json:"title"`
	Message string `json:"message,omitempty"`
}

type ErrorProjection struct {
	ID        string `json:"id"`
	RepoID    string `json:"repo_id,omitempty"`
	Timestamp string `json:"timestamp"`
	Code      string `json:"code"`
	Severity  string `json:"severity"`
	Hint      string `json:"hint,omitempty"`
	Message   string `json:"message"`
}

type ActivityProjection struct {
	RepoID   string `json:"repo_id"`
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	Stage    string `json:"stage"`
	Updated  string `json:"updated_at"`
	Revision int64  `json:"revision,omitempty"`
	ErrorID  string `json:"error_id,omitempty"`
	Size     *int64 `json:"size,omitempty"`
}

type JournalProjection struct {
	Timestamp    string `json:"timestamp"`
	ID           string `json:"id"`
	RelativeTime string `json:"relative_time"`
	ExactTime    string `json:"exact_time"`
	Repository   string `json:"repository"`
	Summary      string `json:"summary"`
	Details      string `json:"details,omitempty"`
	// SummaryMessage and DetailsMessages carry the sentence as a catalogue key
	// and its arguments, for the entries whose count has to agree with a noun.
	// The renderer inflects them through Intl.PluralRules; Summary and Details
	// hold the same sentence with the bare number, which is all Go can say.
	SummaryMessage  *journal.Message  `json:"summary_message,omitempty"`
	DetailsMessages []journal.Message `json:"details_messages,omitempty"`
	// Diagnostics is the daemon's raw text for an entry the catalogue could
	// not name. The full journal shows it as diagnostics; nothing folds it
	// into a sentence, and the tray never receives it.
	Diagnostics string `json:"diagnostics,omitempty"`
	Severity    string `json:"severity,omitempty"`
	Emphasized  bool   `json:"emphasized"`
}

// DetachmentProjection is one ended relationship, ready to render.
//
// Go decides whether this is a current ending and whether reactivation is
// required. The renderer localizes that established fact and its timestamp;
// localization never changes relationship lifetime or action eligibility.
type DetachmentProjection struct {
	Timestamp    string `json:"timestamp"`
	ServerID     string `json:"server_id"`
	Name         string `json:"name"`
	Address      string `json:"address,omitempty"`
	Cause        string `json:"cause"`
	RelativeTime string `json:"relative_time"`
	ExactTime    string `json:"exact_time"`
	Summary      string `json:"summary"`
	// NeedsReactivation is true only when the server revoked this client.
	// A self-detachment is finished; nothing is left to do about it.
	NeedsReactivation bool `json:"needs_reactivation"`
	// WorkingCopies are the local paths whose files stayed on this disk.
	// Revealed by the panel only after a deliberate click: leaving them on
	// screen is the exposure r790 removed, and a heading does not fix it.
	WorkingCopies []string `json:"working_copies,omitempty"`
}

type NoticeProjection struct {
	ServerID   string `json:"server_id,omitempty"`
	Source     string `json:"source,omitempty"`
	Status     string `json:"status,omitempty"`
	Severity   string `json:"severity,omitempty"`
	Stale      bool   `json:"stale,omitempty"`
	ObservedAt string `json:"observed_at,omitempty"`
	ID         string `json:"id"`
	RepoID     string `json:"repo_id,omitempty"`
	Revision   int64  `json:"revision,omitempty"`
	Title      string `json:"title"`
	CreatedAt  string `json:"created_at"`
	Acked      bool   `json:"acked"`
	CanAck     bool   `json:"can_ack"`
}

type DashboardPublicShareProjection struct {
	ObservedAt        string `json:"observed_at,omitempty"`
	Stale             bool   `json:"stale"`
	ChannelID         string `json:"channel_id"`
	ServerID          string `json:"server_id"`
	RepoID            string `json:"repo_id"`
	Repository        string `json:"repository"`
	Address           string `json:"address"`
	State             string `json:"state"`
	SourceRoot        string `json:"source_root,omitempty"`
	UpdatedAt         string `json:"updated_at,omitempty"`
	RecipientCount    int    `json:"recipient_count"`
	ObjectCount       int    `json:"object_count"`
	PasswordProtected bool   `json:"password_protected"`
	FollowHead        bool   `json:"follow_head"`
	CanOpen           bool   `json:"can_open"`
	CanRevoke         bool   `json:"can_revoke"`
}

type UpdateProjection struct {
	State            string `json:"state"`
	Channel          string `json:"channel,omitempty"`
	CurrentVersion   string `json:"current_version"`
	AvailableVersion string `json:"available_version,omitempty"`
	Summary          string `json:"summary,omitempty"`
	RestartRequired  bool   `json:"restart_required"`
	Download         string `json:"download,omitempty"`
	DownloadedBytes  int64  `json:"downloaded_bytes,omitempty"`
	DownloadTotal    int64  `json:"download_total,omitempty"`
}

func newGUIService(client guiapp.DaemonClient) *GUIService {
	return newGUIServiceWithProjection(client, nil, nil)
}

func newGUIServiceWithProjection(client guiapp.DaemonClient, mirror *projectionmirror.Store, offlineActivations []contract.ActivationStatus) *GUIService {
	service := &GUIService{
		brandingByRealm:     make(map[string]string),
		brandingRequested:   make(map[string]bool),
		brandingKeyByServer: make(map[string]string),
		snapshot: Snapshot{
			Stale:               true,
			IconState:           string(guiapp.IconDisconnected),
			Capabilities:        []string{},
			Servers:             []ServerProjection{},
			Repositories:        []RepoProjection{},
			Reservations:        []ReservationProjection{},
			LockReleaseRequests: []LockReleaseProjection{},
			Errors:              []ErrorProjection{},
			Activity:            []ActivityProjection{},
			Journal:             []JournalProjection{},
			Notices:             []NoticeProjection{},
			Detachments:         []DetachmentProjection{},
			PublicShares:        []DashboardPublicShareProjection{},
			ClientVersion:       clientVersion(),
		},
	}
	if blobs, ok := client.(guiBlobClient); ok {
		service.guiBlobs = blobs
	}
	if branding, ok := client.(realmBrandingClient); ok {
		service.branding = branding
	}
	service.runner = guiapp.New(guiapp.Config{
		Client: client, OnChange: service.onChange,
		Mirror: mirror, OfflineActivations: offlineActivations,
	})
	return service
}

func (service *GUIService) attachEmitter(emitter snapshotEmitter) {
	service.mu.Lock()
	service.emitter = emitter
	service.mu.Unlock()
}

// attachProgress gives the action controller the overlay that explains long
// waits (progress_service.go).
func (service *GUIService) attachProgress(progress *ProgressService) {
	service.mu.Lock()
	service.progress = progress
	service.mu.Unlock()
}

// progressPresenter is nil when no overlay is attached, never a typed nil.
func (service *GUIService) progressPresenter() platform.ProgressPresenter {
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.progress == nil {
		return nil
	}
	return service.progress
}

func (service *GUIService) attachActions(actions chan<- tray.Intent) {
	service.mu.Lock()
	service.actions = actions
	service.mu.Unlock()
}

func (service *GUIService) attachSnapshotObserver(observer func(Snapshot)) {
	service.mu.Lock()
	service.observer = observer
	current := service.snapshot
	service.mu.Unlock()
	if observer != nil {
		observer(current)
	}
}

func (service *GUIService) run(ctx context.Context) {
	service.mu.Lock()
	service.ctx = ctx
	service.mu.Unlock()
	if service.localAllocation != nil {
		go service.localAllocation.Run(ctx, service.allocationChanged)
	}
	service.runner.Run(ctx)
}

// Snapshot returns what the IPC presentation model currently knows.  It never
// reads the filesystem, repository metadata or server configuration itself.
func (service *GUIService) Snapshot() Snapshot {
	service.mu.RLock()
	defer service.mu.RUnlock()
	return service.snapshot
}

// Trigger translates a closed set of browser gestures into the same intents
// consumed by the Fyne composition root. Acceptance means queued, never that
// the operation succeeded; the controller and daemon still decide the result.
func (service *GUIService) Trigger(request ActionRequest) ActionAcceptance {
	service.actionAdmission.RLock()
	defer service.actionAdmission.RUnlock()
	if service.recoveringDisplay {
		return ActionAcceptance{Code: "actions_unavailable"}
	}
	request.Kind = strings.TrimSpace(request.Kind)
	request.RepoID = strings.TrimSpace(request.RepoID)
	request.ServerID = strings.TrimSpace(request.ServerID)
	request.ReservationID = strings.TrimSpace(request.ReservationID)
	request.LockReleaseRequestID = strings.TrimSpace(request.LockReleaseRequestID)
	request.NoticeID = strings.TrimSpace(request.NoticeID)
	request.ChannelID = strings.TrimSpace(request.ChannelID)
	request.ChannelIDs = cleanUniqueStrings(request.ChannelIDs)
	request.Path = strings.TrimSpace(request.Path)

	service.mu.RLock()
	vm := service.view
	actions := service.actions
	service.mu.RUnlock()
	if actions == nil {
		return ActionAcceptance{Code: "actions_unavailable"}
	}
	intent, allowed := translateAction(vm, request)
	if !allowed {
		return ActionAcceptance{Code: "action_unavailable", Reason: rejectedActionReason(vm, request)}
	}
	tracked := pendingActionFor(vm, request, service.actionSeq.Add(1), service.localizeText)
	if tracked.ID != "" && service.runner != nil {
		if !service.runner.StartAction(tracked) {
			return ActionAcceptance{Code: "action_queue_busy"}
		}
		intent.ActionID = tracked.ID
	}
	select {
	case actions <- intent:
		return ActionAcceptance{Accepted: true}
	default:
		if tracked.ID != "" && service.runner != nil {
			service.runner.FinishAction(tracked.ID)
		}
		return ActionAcceptance{Code: "action_queue_busy"}
	}
}

func pendingActionFor(vm guiapp.ViewModel, request ActionRequest, sequence uint64, texts ...func(string, string) string) guiapp.PendingAction {
	text := func(_ string, fallback string) string { return fallback }
	if len(texts) > 0 && texts[0] != nil {
		text = texts[0]
	}
	action := guiapp.PendingAction{Kind: request.Kind, StartedAt: time.Now()}
	switch request.Kind {
	case string(tray.IntentLock):
		action.Label = text("pending.lock", "Zakładanie blokady")
		action.RepoID = request.RepoID
		action.ReservationDelta = 1
	case string(tray.IntentUnlock):
		action.Label = text("pending.unlock", "Zwalnianie blokady")
		action.RepoID = request.RepoID
		action.ReservationDelta = -1
	case string(tray.IntentReleaseReservation):
		action.Label = text("pending.unlock", "Zwalnianie blokady")
		action.ReservationDelta = -1
		if reservation, ok := projectedReservation(vm, request.ReservationID); ok {
			action.RepoID = reservation.RepoID
			action.ServerID = reservation.ServerID
		}
	default:
		return guiapp.PendingAction{}
	}
	if action.ServerID == "" && action.RepoID != "" {
		if repo, ok := projectedRepo(vm, action.RepoID); ok {
			action.ServerID = repo.ServerID
			action.BaselineReservations = repo.ReservationCount
		}
	}
	if action.RepoID != "" && action.BaselineReservations == 0 {
		if repo, ok := projectedRepo(vm, action.RepoID); ok {
			action.BaselineReservations = repo.ReservationCount
		}
	}
	for _, server := range vm.Servers {
		if server.ID == action.ServerID {
			action.BaselineReservationsKnown = server.ReservationsKnown
			break
		}
	}
	action.ID = request.Kind + ":" + fmt.Sprint(sequence)
	return action
}

// Refresh is a presentation intent: ask the shared IPC model to fetch a fresh
// authoritative snapshot without tearing down its event subscription.
func (service *GUIService) Refresh() {
	service.runner.Refresh()
}

// Reconnect is a presentation intent used by the offline screen.
func (service *GUIService) Reconnect() {
	service.runner.Reconnect()
}

func (service *GUIService) onChange(vm guiapp.ViewModel) {
	// One place renders the daemon's messages, so the window, the tray and
	// the journal cannot disagree about what an error says, and a language
	// change reaches all three at once.
	service.renderDomainErrors(&vm)
	daemonView := vm
	vm = service.applyRepoNames(vm)
	next := projectViewModel(vm, journal.Texts{Chrome: service.localizeText, Hint: service.domainHint})
	markOwnNames(&next, daemonView)

	service.mu.Lock()
	requests := service.applyRealmBrandingLocked(vm, &next)
	if service.localAllocation != nil {
		roots, busy := allocationRoots(vm)
		service.localAllocation.Update(roots, busy)
		applyLocalAllocation(&next, service.localAllocation)
	}
	reconnected := vm.Connected && !service.snapshot.Connected
	next.connectionEpoch = service.snapshot.connectionEpoch
	if next.Connected != service.snapshot.Connected || next.Stale != service.snapshot.Stale {
		next.connectionEpoch++
	}
	next.Revision = service.snapshot.Revision + 1
	service.snapshot = next
	service.view = vm
	service.daemonView = daemonView
	observer := service.observer
	service.mu.Unlock()
	if reconnected {
		// The daemon on the other end of a new connection may be a different
		// build serving a different catalogue, so the held one is re-read
		// rather than trusted across the gap.
		go service.domainCatalogue.Load().refresh()
	}
	for _, request := range requests {
		go service.loadRealmBranding(request)
	}

	service.emitSnapshot()
	if observer != nil {
		observer(next)
	}
}

type realmBrandingRequest struct {
	serverID string
	key      string
}

// applyRealmBrandingLocked joins two IPC answers in the Go projection: the
// ordinary status snapshot names the active realm, while the public-branding
// command supplies its presentation colour. The browser receives only the
// resulting #RRGGBB value and never invents a colour from a server name.
func (service *GUIService) applyRealmBrandingLocked(vm guiapp.ViewModel, snapshot *Snapshot) []realmBrandingRequest {
	var requests []realmBrandingRequest
	servers := make(map[string]guiapp.ServerViewModel, len(vm.Servers))
	for _, server := range vm.Servers {
		servers[server.ID] = server
	}
	for i := range snapshot.Servers {
		server, ok := servers[snapshot.Servers[i].ID]
		if !ok || strings.TrimSpace(server.RealmID) == "" {
			continue
		}
		key := server.ID + "\x00" + server.RealmID
		service.brandingKeyByServer[server.ID] = key
		if accent := service.brandingByRealm[key]; accent != "" {
			snapshot.Servers[i].AccentColor = accent
			continue
		}
		if vm.Connected && !vm.Stale && service.branding != nil && !service.brandingRequested[key] {
			service.brandingRequested[key] = true
			requests = append(requests, realmBrandingRequest{serverID: server.ID, key: key})
		}
	}
	return requests
}

func (service *GUIService) loadRealmBranding(request realmBrandingRequest) {
	service.mu.RLock()
	ctx := service.ctx
	branding := service.branding
	service.mu.RUnlock()
	if ctx == nil || branding == nil {
		return
	}
	requestCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	result, err := branding.RealmPublicBranding(requestCtx, request.serverID)
	if err != nil || result == nil {
		return
	}
	normalized, err := realmbranding.Normalize(result.Branding)
	if err != nil {
		return
	}
	service.rememberRealmBranding(request.serverID, request.key, normalized.LeadingColor)
}

func (service *GUIService) rememberRealmBranding(serverID, key, accent string) {
	normalized, err := realmbranding.Normalize(realmbranding.Branding{LeadingColor: accent})
	if err != nil {
		return
	}
	accent = normalized.LeadingColor
	service.mu.Lock()
	if service.brandingKeyByServer[serverID] != key {
		service.mu.Unlock()
		return
	}
	service.brandingByRealm[key] = accent
	next := service.snapshot
	next.Servers = append([]ServerProjection(nil), service.snapshot.Servers...)
	changed := false
	for i := range next.Servers {
		if next.Servers[i].ID == serverID && next.Servers[i].AccentColor != accent {
			next.Servers[i].AccentColor = accent
			changed = true
		}
	}
	if !changed {
		service.mu.Unlock()
		return
	}
	next.Revision++
	service.snapshot = next
	observer := service.observer
	service.mu.Unlock()
	service.emitSnapshot()
	if observer != nil {
		observer(next)
	}
}

func (service *GUIService) rememberCurrentRealmBranding(serverID, accent string) {
	service.mu.RLock()
	key := service.brandingKeyByServer[serverID]
	service.mu.RUnlock()
	if key != "" {
		service.rememberRealmBranding(serverID, key, accent)
	}
}

func (service *GUIService) viewModel() guiapp.ViewModel {
	service.mu.RLock()
	defer service.mu.RUnlock()
	return service.view
}

func (service *GUIService) emitActionFeedback(feedback ActionFeedback) {
	service.mu.RLock()
	emitter := service.emitter
	service.mu.RUnlock()
	if emitter != nil {
		emitter.Emit(actionFeedbackEvent, feedback)
	}
}

func translateAction(vm guiapp.ViewModel, request ActionRequest) (tray.Intent, bool) {
	switch request.Kind {
	case string(tray.IntentPauseRepository), string(tray.IntentResumeRepository):
		for _, repo := range vm.Repos {
			if repo.ID == request.RepoID && repo.ServerID == request.ServerID {
				return tray.Intent{Kind: tray.IntentKind(request.Kind), RepoID: repo.ID, ServerID: repo.ServerID}, vm.CanPauseRepository(repo)
			}
		}
		return tray.Intent{}, false
	case string(tray.IntentBrowseShelf):
		_, allowed := vm.ShelfParent(request.ServerID, request.RepoID)
		return tray.Intent{Kind: tray.IntentBrowseShelf, ServerID: request.ServerID, RepoID: request.RepoID}, allowed
	case string(tray.IntentPauseSync), string(tray.IntentResumeSync):
		return tray.Intent{Kind: tray.IntentKind(request.Kind)}, vm.Connected && !vm.Stale && vm.Capabilities[contract.CapSyncPause]
	case string(tray.IntentActivate):
		return tray.Intent{Kind: tray.IntentActivate}, true
	case string(tray.IntentActivateDemo):
		return tray.Intent{Kind: tray.IntentActivateDemo}, vm.CanActivateDemo()
	case string(tray.IntentPairMobileDevice):
		server, ok := vm.PairableServer()
		if !vm.CanPairMobile() || !ok {
			return tray.Intent{}, false
		}
		return tray.Intent{Kind: tray.IntentPairMobileDevice, ServerID: server.ID}, true
	case string(tray.IntentRestartFileES):
		return tray.Intent{Kind: tray.IntentRestartFileES}, vm.CanRestartFileES()
	case string(tray.IntentShutdownFileES):
		return tray.Intent{Kind: tray.IntentShutdownFileES}, vm.CanShutdownFileES()
	case string(tray.IntentUpdatePlan):
		return tray.Intent{Kind: tray.IntentUpdatePlan}, vm.CanPlanUpdate()
	case string(tray.IntentUpdateApply):
		return tray.Intent{Kind: tray.IntentUpdateApply}, vm.CanApplyUpdate()
	case string(tray.IntentReleaseReservation):
		reservation, ok := projectedReservation(vm, request.ReservationID)
		allowed := ok && reservation.CanRelease && vm.CanReleaseReservations() && viewHasServer(vm, reservation.ServerID)
		return tray.Intent{Kind: tray.IntentReleaseReservation, ReservationID: request.ReservationID}, allowed
	case string(tray.IntentRequestLockRelease):
		reservation, ok := projectedReservation(vm, request.ReservationID)
		allowed := ok && !reservation.CanRelease && vm.CanRequestLockRelease() && !hasProjectedLockRelease(vm, reservation)
		return tray.Intent{Kind: tray.IntentRequestLockRelease, ReservationID: request.ReservationID}, allowed
	case string(tray.IntentDismissLockRelease), string(tray.IntentAcceptLockRelease):
		projected, ok := projectedLockRelease(vm, request.LockReleaseRequestID)
		if !ok || projected.Role != "holder" || projected.State != "pending" {
			return tray.Intent{}, false
		}
		kind := tray.IntentDismissLockRelease
		allowed := vm.CanDismissLockRelease()
		if request.Kind == string(tray.IntentAcceptLockRelease) {
			kind = tray.IntentAcceptLockRelease
			allowed = vm.CanAcceptLockRelease()
		}
		return tray.Intent{Kind: kind, LockReleaseRequestID: request.LockReleaseRequestID}, allowed
	case string(tray.IntentAckNotice):
		allowed := vm.Connected && !vm.Stale && vm.CanAckNotices() && projectedNotice(vm, request.NoticeID)
		return tray.Intent{Kind: tray.IntentAckNotice, NoticeID: request.NoticeID}, allowed
	case string(tray.IntentManagePublicShares), string(tray.IntentRevokePublicShare):
		share, ok := projectedPublicShare(vm, request.ServerID, request.RepoID, request.ChannelID)
		if !ok || share.Stale || !vm.CanManagePublicShares() {
			return tray.Intent{}, false
		}
		kind := tray.IntentManagePublicShares
		allowed := true
		if request.Kind == string(tray.IntentRevokePublicShare) {
			kind = tray.IntentRevokePublicShare
			allowed = strings.EqualFold(strings.TrimSpace(share.State), "active")
		}
		return tray.Intent{Kind: kind, ServerID: share.ServerID, RepoID: share.RepoID, ChannelID: share.ChannelID}, allowed
	case string(tray.IntentRevokePublicShares):
		channelIDs := cleanUniqueStrings(request.ChannelIDs)
		if !vm.CanManagePublicShares() || request.ServerID == "" || len(channelIDs) == 0 {
			return tray.Intent{}, false
		}
		for _, channelID := range channelIDs {
			share, ok := projectedPublicShareByChannel(vm, channelID)
			if !ok || share.Stale || share.ServerID != request.ServerID || !strings.EqualFold(strings.TrimSpace(share.State), "active") {
				return tray.Intent{}, false
			}
		}
		return tray.Intent{Kind: tray.IntentRevokePublicShares, ServerID: request.ServerID, ChannelIDs: channelIDs}, true
	case string(tray.IntentBrowseHistory):
		if !vm.CanBrowseHistory() {
			return tray.Intent{}, false
		}
		intent := tray.Intent{Kind: tray.IntentBrowseHistory, ServerID: request.ServerID, RepoID: request.RepoID}
		if request.RepoID == "" {
			return intent, true
		}
		repo, ok := projectedRepo(vm, request.RepoID)
		return intent, ok && repo.ServerID == request.ServerID
	case string(tray.IntentReviewConflicts):
		repo, ok := projectedRepo(vm, request.RepoID)
		allowed := ok && repo.ServerID == request.ServerID && repo.Purpose == "" && repo.Attached &&
			!repo.ServerDeleted && (repo.Conflicts > 0 || repo.CaseRenamePending) && (repo.Access == "r" || repo.Access == "rw") &&
			vm.Connected && !vm.Stale && vm.CanReviewConflicts()
		return tray.Intent{Kind: tray.IntentReviewConflicts, ServerID: repo.ServerID, RepoID: repo.ID}, allowed
	case string(tray.IntentResolveIntents), string(tray.IntentResolveCommitRecovery):
		repo, ok := projectedRepo(vm, request.RepoID)
		allowed := ok && repo.ServerID == request.ServerID && repo.Purpose == "" && repo.Attached && !repo.ServerDeleted && repo.Access == "rw" && vm.Connected && !vm.Stale
		if request.Kind == string(tray.IntentResolveCommitRecovery) {
			allowed = allowed && repo.CommitRecoveryRequired && vm.CanResolveCommitRecovery()
		} else {
			allowed = allowed && repo.Pending.RenameUncertain > 0 && vm.CanResolveIntents()
		}
		return tray.Intent{Kind: tray.IntentKind(request.Kind), ServerID: repo.ServerID, RepoID: repo.ID}, allowed
	case string(tray.IntentSettings):
		intent := tray.Intent{Kind: tray.IntentSettings, ServerID: request.ServerID, RepoID: request.RepoID}
		if request.RepoID == "" {
			return intent, viewHasServer(vm, request.ServerID)
		}
		repo, ok := projectedRepo(vm, request.RepoID)
		return intent, ok && repo.ServerID == request.ServerID && viewHasServer(vm, request.ServerID)
	}
	repo, ok := projectedRepo(vm, request.RepoID)
	if !ok {
		return tray.Intent{}, false
	}
	switch request.Kind {
	case string(tray.IntentDownloadRecovery):
		allowed := repo.ServerDeleted && repo.RecoveryAvailable && repo.RecoveryOperationID != ""
		return tray.Intent{Kind: tray.IntentDownloadRecovery, RepoID: repo.ID, ServerID: repo.ServerID, RecoveryOperationID: repo.RecoveryOperationID}, allowed
	case string(tray.IntentDetachRepository):
		return tray.Intent{Kind: tray.IntentDetachRepository, RepoID: repo.ID, ServerID: repo.ServerID}, vm.CanDetachDeletedCopy(repo)
	case string(tray.IntentRenameUnportable):
		// Only a path this repository is actually refusing may be renamed. The
		// list is the daemon's, recomputed from disk, so an interface that has
		// gone stale cannot ask for a rename of something already fixed.
		refused := false
		for _, name := range repo.UnportableNames {
			if name.Path == request.Path {
				refused = true
				break
			}
		}
		return tray.Intent{Kind: tray.IntentRenameUnportable, RepoID: repo.ID, ServerID: repo.ServerID, Path: request.Path}, refused && repo.Attached
	case string(tray.IntentDismissRecovery):
		allowed := vm.CanDismissRecovery() && repo.ServerDeleted && repo.RecoveryAvailable && repo.RecoveryOperationID != ""
		return tray.Intent{Kind: tray.IntentDismissRecovery, RepoID: repo.ID, ServerID: repo.ServerID, RecoveryOperationID: repo.RecoveryOperationID}, allowed
	case string(tray.IntentRetryLifecycle):
		return tray.Intent{Kind: tray.IntentRetryLifecycle, RepoID: repo.ID, ServerID: repo.ServerID}, canRetryDeletion(vm, repo)
	case string(tray.IntentOpenFolder):
		return tray.Intent{Kind: tray.IntentOpenFolder, RepoID: repo.ID}, repo.CanOpenLocalFolder()
	case string(tray.IntentAttachRepository):
		allowed := repo.Purpose == "" && repo.LocalCopy == nil && !repo.Attached && repo.DisplayState() == guiapp.RepoDisplayUnattached && vm.CanAttachRepository()
		return tray.Intent{Kind: tray.IntentAttachRepository, RepoID: repo.ID, ServerID: repo.ServerID}, allowed
	case string(tray.IntentCreateAnchor):
		return tray.Intent{Kind: tray.IntentCreateAnchor, RepoID: repo.ID, ServerID: repo.ServerID}, canCreateAnchor(vm, repo)
	case string(tray.IntentRepairAnchor):
		return tray.Intent{Kind: tray.IntentRepairAnchor, RepoID: repo.ID, ServerID: repo.ServerID}, anchorDamageEntries(repo) > 0
	case string(tray.IntentLock):
		allowed := repo.Purpose == "" && vm.CanMutateLock() && repo.Attached && repo.CanWrite() && strings.TrimSpace(repo.LocalPath) != "" && serverAllowsLock(vm, repo.ServerID)
		return tray.Intent{Kind: tray.IntentLock, RepoID: repo.ID}, allowed
	case string(tray.IntentUnlock):
		allowed := repo.Purpose == "" && vm.CanMutateUnlock() && repo.Attached && repo.CanWrite() && strings.TrimSpace(repo.LocalPath) != "" && repo.ReservationCount > 0
		return tray.Intent{Kind: tray.IntentUnlock, RepoID: repo.ID}, allowed
	case string(tray.IntentPublish):
		allowed := repo.ChangeStorm == nil && repo.Purpose == "" && vm.Connected && !vm.Stale && vm.CanPublish() && repo.Attached && repo.CanWrite() && strings.TrimSpace(repo.LocalPath) != ""
		return tray.Intent{Kind: tray.IntentPublish, RepoID: repo.ID}, allowed
	case string(tray.IntentReviewQuarantine):
		allowed := vm.CanReviewQuarantine() && repo.Purpose == clientview.PurposeUploadTrash && serverOwnsRepo(vm, repo)
		return tray.Intent{Kind: tray.IntentReviewQuarantine, RepoID: repo.ID, ServerID: repo.ServerID}, allowed
	default:
		return tray.Intent{}, false
	}
}

// canCreateAnchor: a repository without a copy here, on a daemon that can make
// Explorer anchors (helper present).
// anchorDamageEntries: what the repair would remove, for an attached folder
// with a usable path only.
func anchorDamageEntries(repo guiapp.RepoViewModel) int {
	if !repo.Attached || repo.AnchorDamage == nil || repo.AnchorDamage.Entries < 1 || strings.TrimSpace(repo.LocalPath) == "" {
		return 0
	}
	return repo.AnchorDamage.Entries
}

func canCreateAnchor(vm guiapp.ViewModel, repo guiapp.RepoViewModel) bool {
	if vm.VirtualFolders != nil && !vm.VirtualFolders.Servers[repo.ServerID] {
		return false
	}
	return repo.Purpose == "" && repo.LocalCopy == nil && !repo.Attached && repo.DisplayState() == guiapp.RepoDisplayUnattached && vm.CanAttachRepository() && vm.HasCap(contract.CapRepoExplorerAnchor)
}

// canRetryDeletion: a deleted repository whose deletion stopped on an error.
func canRetryDeletion(vm guiapp.ViewModel, repo guiapp.RepoViewModel) bool {
	return repo.ServerDeleted && repo.CanRetryLifecycle && repo.LifecycleOperationID != "" && vm.CanRepairRepositoryLifecycle()
}

func projectedNotice(vm guiapp.ViewModel, noticeID string) bool {
	for _, notice := range vm.Notices {
		if notice.ID == noticeID && !notice.Acked {
			return true
		}
	}
	return false
}

func projectedPublicShare(vm guiapp.ViewModel, serverID, repoID, channelID string) (guiapp.PublicShareViewModel, bool) {
	for _, share := range vm.PublicShares {
		if share.ServerID == serverID && share.RepoID == repoID && share.ChannelID == channelID {
			return share, true
		}
	}
	return guiapp.PublicShareViewModel{}, false
}

func projectedPublicShareByChannel(vm guiapp.ViewModel, channelID string) (guiapp.PublicShareViewModel, bool) {
	for _, share := range vm.PublicShares {
		if share.ChannelID == channelID && channelID != "" {
			return share, true
		}
	}
	return guiapp.PublicShareViewModel{}, false
}

func cleanUniqueStrings(values []string) []string {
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

func projectedReservation(vm guiapp.ViewModel, reservationID string) (guiapp.Reservation, bool) {
	for _, reservation := range vm.Reservations {
		if reservation.ID == reservationID {
			return reservation, true
		}
	}
	return guiapp.Reservation{}, false
}

func projectedLockRelease(vm guiapp.ViewModel, requestID string) (guiapp.LockReleaseRequest, bool) {
	for _, request := range vm.LockReleaseRequests {
		if request.ID == requestID {
			return request, true
		}
	}
	return guiapp.LockReleaseRequest{}, false
}

func hasProjectedLockRelease(vm guiapp.ViewModel, reservation guiapp.Reservation) bool {
	for _, request := range vm.LockReleaseRequests {
		if request.Role == "requester" && request.ServerID == reservation.ServerID && request.RepoID == reservation.RepoID && request.Path == reservation.Path && request.ObservedLockID == reservation.Token && request.State != "expired" {
			return true
		}
	}
	return false
}

func viewHasServer(vm guiapp.ViewModel, serverID string) bool {
	for _, server := range vm.Servers {
		if server.ID == serverID {
			return true
		}
	}
	return false
}

func serverOwnsRepo(vm guiapp.ViewModel, repo guiapp.RepoViewModel) bool {
	for _, server := range vm.Servers {
		if server.ID == repo.ServerID {
			return server.Owns(repo)
		}
	}
	return false
}

func projectedRepo(vm guiapp.ViewModel, repoID string) (guiapp.RepoViewModel, bool) {
	for _, repo := range vm.Repos {
		if repo.ID == repoID {
			return repo, true
		}
	}
	return guiapp.RepoViewModel{}, false
}

func serverAllowsLock(vm guiapp.ViewModel, serverID string) bool {
	for _, server := range vm.Servers {
		if server.ID == serverID {
			return server.RealmID == "" || server.RealmAlias != ""
		}
	}
	return true
}

func projectViewModel(vm guiapp.ViewModel, texts journal.Texts) Snapshot {
	return projectViewModelAt(vm, time.Now(), texts)
}

func projectViewModelAt(vm guiapp.ViewModel, now time.Time, texts journal.Texts) Snapshot {
	result := Snapshot{
		trayCauses:              vm.IconCauses(),
		Connected:               vm.Connected,
		QueueScan:               vm.QueueScan,
		Stale:                   vm.Stale,
		DaemonState:             vm.DaemonState,
		MemorySafety:            vm.MemorySafety,
		SyncPause:               vm.SyncPause,
		UptimeSec:               vm.UptimeSec,
		IconState:               string(vm.Icon),
		Capabilities:            make([]string, 0, len(vm.Capabilities)),
		Servers:                 make([]ServerProjection, 0, len(vm.Servers)),
		Repositories:            make([]RepoProjection, 0, len(vm.Repos)),
		Reservations:            make([]ReservationProjection, 0, len(vm.Reservations)),
		LockReleaseRequests:     make([]LockReleaseProjection, 0, len(vm.LockReleaseRequests)),
		Errors:                  make([]ErrorProjection, 0, len(vm.Errors)),
		Activity:                make([]ActivityProjection, 0, len(vm.Activity)),
		Journal:                 []JournalProjection{},
		PendingActions:          make([]PendingActionProjection, 0, len(vm.PendingActions)),
		Notices:                 make([]NoticeProjection, 0, len(vm.Notices)),
		Detachments:             make([]DetachmentProjection, 0, len(vm.Detachments)),
		ClientVersion:           clientVersion(),
		Projection:              projectFreshness(vm),
		ReservationStatus:       projectReservationAvailability(vm),
		DemoActivationAvailable: vm.CanActivateDemo(),
	}
	if !vm.LastRefresh.IsZero() {
		result.LastRefresh = vm.LastRefresh.Format(time.RFC3339)
	}
	for capability, enabled := range vm.Capabilities {
		if enabled {
			result.Capabilities = append(result.Capabilities, capability)
		}
	}
	sort.Strings(result.Capabilities)

	for _, server := range vm.Servers {
		result.Servers = append(result.Servers, ServerProjection{
			VirtualFolders: virtualFoldersForServer(vm, server.ID),
			ID:             server.ID, DisplayName: server.DisplayName, Address: server.Address,
			ClientRole: server.ClientRole, RealmAlias: server.RealmAlias, RealmID: server.RealmID, GUIScope: guiScope(server.ID, server.RealmID),
			Health:          projectServerHealth(vm, server),
			RepositoryCount: len(server.Repos), RepositoriesReady: server.RepositoriesReady,
			PendingRequiredRepos:  server.PendingRequiredRepos,
			ReservationCount:      server.ReservationCount,
			SessionTimeoutMinutes: server.SessionTimeoutMin,
			DemoExpiresAt:         server.DemoExpiresAt,
			StorageCapacity:       server.StorageCapacity,
		})
	}
	serversByID := make(map[string]guiapp.ServerViewModel, len(vm.Servers))
	for _, server := range vm.Servers {
		serversByID[server.ID] = server
	}
	repoNames := make(map[string]string, len(vm.Repos))
	for _, repo := range vm.Repos {
		repoNames[repo.ServerID+"\x00"+repo.ID] = firstNonBlank(repo.DisplayName, repo.ID)
	}
	requesterByLock := make(map[string]guiapp.LockReleaseRequest)
	for _, request := range vm.LockReleaseRequests {
		if request.Role == "requester" {
			requesterByLock[lockReleaseKey(request.ServerID, request.RepoID, request.Path, request.ObservedLockID)] = request
		}
		result.LockReleaseRequests = append(result.LockReleaseRequests, LockReleaseProjection{
			ID: request.ID, ServerID: request.ServerID, RepoID: request.RepoID,
			Repository: firstNonBlank(repoNames[request.ServerID+"\x00"+request.RepoID], request.RepoID),
			Path:       request.Path, Role: request.Role, CounterpartyRealmAlias: request.CounterpartyRealmAlias,
			State: request.State, CreatedAt: request.CreatedAt, UpdatedAt: request.UpdatedAt, ExpiresAt: request.ExpiresAt,
			CanDismiss: request.Role == "holder" && request.State == "pending" && vm.CanDismissLockRelease(),
			CanAccept:  request.Role == "holder" && request.State == "pending" && vm.CanAcceptLockRelease(),
		})
	}
	for _, repo := range vm.Repos {
		operation := ""
		if repo.CurrentOp != nil {
			operation = *repo.CurrentOp
		}
		canOpen := repo.CanOpenLocalFolder()
		runtimeOpen := repo.Attached && canOpen
		localPresence, localKind := "", ""
		if repo.LocalCopy != nil {
			localPresence, localKind = repo.LocalCopy.Presence, repo.LocalCopy.Kind
		}
		localWaitingConnection := localPresence == "present" && repo.Connectivity == contract.ConnOffline
		if server, ok := serversByID[repo.ServerID]; ok && localPresence == "present" {
			localWaitingConnection = localWaitingConnection || projectServerHealth(vm, server) == "server_unavailable"
		}
		ordinary := repo.Purpose == ""
		canAttach := ordinary && repo.LocalCopy == nil && !repo.Attached && repo.DisplayState() == guiapp.RepoDisplayUnattached && vm.CanAttachRepository()
		canBrowseHead := ordinary && !repo.ServerDeleted && (repo.Access == "r" || repo.Access == "rw") &&
			(!repo.Attached || repo.Sparse) && vm.Connected && !vm.Stale && vm.HasCap(contract.CapRepoHeadBrowse)
		canLock := ordinary && vm.CanMutateLock() && runtimeOpen && repo.CanWrite() && serverAllowsLock(vm, repo.ServerID)
		canUnlock := ordinary && vm.CanMutateUnlock() && runtimeOpen && repo.CanWrite() && repo.ReservationCount > 0
		canPublish := !repo.SyncPause.Paused && repo.ChangeStorm == nil && ordinary && vm.Connected && !vm.Stale && vm.CanPublish() && runtimeOpen && repo.CanWrite()
		canReviewQuarantine := false
		ownership := "unclassified"
		if server, ok := serversByID[repo.ServerID]; ok && server.RealmID != "" && repo.OwnerRealmID != "" {
			if server.Owns(repo) {
				ownership = "owned"
				canReviewQuarantine = vm.CanReviewQuarantine() && repo.Purpose == clientview.PurposeUploadTrash
			} else {
				ownership = "guest"
			}
		}
		problem, _ := vm.FolderProblem(repo.ID)
		canBrowseShelf := false
		if repo.Purpose == "upload_shelf" {
			_, canBrowseShelf = vm.ShelfParent(repo.ServerID, repo.ID)
		}
		result.Repositories = append(result.Repositories, RepoProjection{
			SyncPause:          repo.SyncPause,
			CanPause:           vm.CanPauseRepository(repo),
			Problem:            problem.Kind,
			AnchorRuntime:      repo.AnchorRuntime,
			CanBrowseShelf:     canBrowseShelf,
			CanDetachLocalCopy: vm.CanDetachDeletedCopy(repo),
			ID:                 repo.ID, ServerID: repo.ServerID, DisplayName: repo.DisplayName,
			LocalPath: repo.LocalPath, URL: repo.URL, Attached: repo.Attached, LocalProvisioning: repo.LocallyProvisioning(),
			LocalCopyPresence: localPresence, LocalCopyKind: localKind,
			LocalCopyWaitingConnection: localWaitingConnection,
			Access:                     repo.Access, Ownership: ownership, AttachmentPolicy: repo.AttachmentPolicy,
			State: repo.State, DisplayState: string(repo.DisplayState()), Connectivity: repo.Connectivity,
			LocalRevision: repo.LocalRev, HeadRevision: repo.HeadRev,
			WorkingCopyBytes: repo.WorkingCopyBytes, WorkingCopySizeKnown: repo.WorkingCopySizeKnown,
			PendingFiles: repo.Pending.Added + repo.Pending.Modified + repo.Pending.Deleted + repo.Pending.Renamed + repo.Pending.RenameUncertain,
			PendingBytes: repo.Pending.TotalBytes, Conflicts: repo.Conflicts, CaseRenamePending: repo.CaseRenamePending,
			PublishFilesDone: publishField(repo.PublishProgress, "files_done"), PublishFilesTotal: publishField(repo.PublishProgress, "files_total"),
			ReconcileProgress:   currentReconcileProgress(repo.ReconcileProgress, vm.Connected && !vm.Stale),
			WorkingCopyRecovery: currentWorkingCopyRecovery(repo.WorkingCopyRecovery, vm.Connected && !vm.Stale),
			Conversion:          repo.Conversion,
			PublishBytesSent:    publishBytes(repo.PublishProgress, false), PublishBytesTotal: publishBytes(repo.PublishProgress, true),
			IntentResolutionRequired: repo.Attached && !repo.ServerDeleted && repo.Pending.RenameUncertain > 0,
			CommitRecoveryRequired:   repo.Attached && !repo.ServerDeleted && repo.CommitRecoveryRequired,
			LastCommitAt:             repo.LastCommitAt,
			CanFoldInactive:          vm.CanFoldInactive(repo),
			UnportableNames:          unportableNames(repo.UnportableNames),
			CurrentOperation:         operation, ReservationCount: repo.ReservationCount,
			ChangeStorm: repo.ChangeStorm,
			CanAttach:   canAttach, CanCreateAnchor: canCreateAnchor(vm, repo), AnchorDamageEntries: anchorDamageEntries(repo), CanBrowseHead: canBrowseHead, Sparse: repo.Attached && repo.Sparse, CanOpen: canOpen, CanLock: canLock, CanUnlock: canUnlock, CanPublish: canPublish, CanReviewQuarantine: canReviewQuarantine,
			Cycle:         CycleProjection{ID: repo.Cycle.ID, Phase: repo.Cycle.Phase, LastTickAt: repo.Cycle.LastTickAt, NextTickAt: repo.Cycle.NextTickAt},
			ServerDeleted: repo.ServerDeleted, LocalCleanupPending: repo.LocalCleanupPending,
			LocalCopyPreserved: repo.LocalCopyPreserved,
			LocalCopyStatus:    repo.LocalCopyStatus,
			RetainUntil:        repo.RetainUntil, RecoveryOperationID: repo.RecoveryOperationID,
			RecoveryAvailable: repo.RecoveryAvailable, CanDismissRecovery: vm.CanDismissRecovery() && repo.ServerDeleted && repo.RecoveryAvailable && repo.RecoveryOperationID != "", RecoveryPending: repo.RecoveryPending, CleanupError: repo.CleanupError, CanRetryLifecycle: canRetryDeletion(vm, repo),
			Purpose:      repo.Purpose,
			ParentRepoID: repo.ParentRepoID,
		})
		if repo.Cycle.Phase == contract.CycleRunning {
			result.CycleRunning = true
		}
		if next, err := time.Parse(time.RFC3339Nano, repo.Cycle.NextTickAt); err == nil {
			current, currentErr := time.Parse(time.RFC3339Nano, result.NextCycleAt)
			if currentErr != nil || next.Before(current) {
				result.NextCycleAt = next.Format(time.RFC3339Nano)
			}
		}
	}
	for _, action := range vm.PendingActions {
		result.PendingActions = append(result.PendingActions, PendingActionProjection{
			ID: action.ID, Kind: action.Kind, RepoID: action.RepoID, ServerID: action.ServerID,
			Label: action.Label, Phase: action.Phase, StartedAt: action.StartedAt.Format(time.RFC3339Nano),
		})
	}
	for _, reservation := range vm.Reservations {
		repository := reservation.RepoID
		for _, repo := range vm.Repos {
			if repo.ID == reservation.RepoID && repo.ServerID == reservation.ServerID {
				if strings.TrimSpace(repo.DisplayName) != "" {
					repository = repo.DisplayName
				}
				break
			}
		}
		request, hasRequest := requesterByLock[lockReleaseKey(reservation.ServerID, reservation.RepoID, reservation.Path, reservation.Token)]
		canRequest := !reservation.CanRelease && vm.CanRequestLockRelease() && (!hasRequest || request.State == "expired")
		result.Reservations = append(result.Reservations, ReservationProjection{
			ID: reservation.ID, ServerID: reservation.ServerID, RepoID: reservation.RepoID,
			Repository: repository, Path: reservation.Path, OwnerLabel: reservation.OwnerLabel,
			CreatedAt:    reservation.CreatedAt,
			CanRelease:   vm.CanReleaseReservations() && reservation.CanRelease,
			LocalChanges: reservation.LocalChanges, ActivePassport: reservation.ActivePassport,
			LockReleaseRequestID: request.ID, LockReleaseState: request.State, CanRequestRelease: canRequest,
		})
	}
	for _, item := range vm.Errors {
		result.Errors = append(result.Errors, ErrorProjection{
			ID: item.ID, RepoID: item.RepoID, Timestamp: item.Timestamp,
			Code: item.Code, Severity: item.Severity, Hint: item.Hint, Message: item.Message,
		})
	}
	for _, item := range vm.Activity {
		result.Activity = append(result.Activity, ActivityProjection{
			RepoID: item.RepoID, Path: item.Path, Kind: item.Kind, Stage: item.Stage,
			Updated: item.UpdatedAt, Revision: item.Revision, ErrorID: item.ErrorID, Size: item.Size,
		})
	}
	for _, entry := range journal.BuildAt(vm, now, texts) {
		result.Journal = append(result.Journal, JournalProjection{
			ID: entry.ID, Timestamp: entry.Timestamp, RelativeTime: entry.RelativeTime, ExactTime: entry.ExactTime,
			Repository: entry.Repo, Summary: entry.Summary, Details: entry.Details,
			SummaryMessage: entry.SummaryMessage, DetailsMessages: entry.DetailsMessages,
			Diagnostics: entry.Diagnostics,
			Severity:    entry.Severity, Emphasized: entry.Emphasized,
		})
	}
	for _, item := range vm.Notices {
		result.Notices = append(result.Notices, NoticeProjection{
			ID: item.ID, RepoID: item.RepoID, Revision: item.Revision,
			ServerID: item.ServerID, Source: item.Source, Status: item.Status, Severity: item.Severity, ObservedAt: item.ObservedAt, Stale: item.Stale,
			Title: item.Title, CreatedAt: item.CreatedAt, Acked: item.Acked,
			CanAck: !item.Acked && vm.Connected && !vm.Stale && vm.CanAckNotices(),
		})
	}
	for _, item := range vm.Detachments {
		// The panel describes how things stand, so a server that is back
		// belongs in the projection rather than in a list of endings. The
		// journal keeps the entry; see DetachmentViewModel.Current.
		if !item.Current() {
			continue
		}
		summary := fmt.Sprintf("Odłączono od „%s”", item.Name())
		if item.DemoExpired() {
			summary = fmt.Sprintf("Demo zakończone · %s", item.Name())
		} else if item.ForceDropped() {
			summary = fmt.Sprintf("Usunięto „%s” z tego komputera", item.Name())
		} else if !item.SelfDetached() {
			summary = fmt.Sprintf("„%s” odłączył tego klienta", item.Name())
		}
		result.Detachments = append(result.Detachments, DetachmentProjection{
			ServerID: item.ServerID, Name: item.Name(), Address: item.Address, Cause: item.Cause, Timestamp: item.At,
			RelativeTime: journal.RelativeTimestamp(item.At, now, texts), ExactTime: journal.ExactTimestamp(item.At),
			Summary: summary, NeedsReactivation: item.NeedsReactivation(), WorkingCopies: item.WorkingCopies,
		})
	}
	result.PublicSharesKnown = vm.PublicSharesKnown
	result.PublicSharesLoading = vm.PublicSharesLoading
	result.PublicSharesStale = vm.PublicSharesStale
	for _, item := range vm.PublicShares {
		address := strings.Trim(strings.TrimSpace(item.Alias)+"/"+strings.Trim(strings.TrimSpace(item.Slug), "/"), "/")
		canOpen := !item.Stale && vm.CanManagePublicShares() && projectedRepoBelongsToServer(vm, item.RepoID, item.ServerID)
		result.PublicShares = append(result.PublicShares, DashboardPublicShareProjection{
			ObservedAt: item.ObservedAt, Stale: item.Stale,
			ChannelID: item.ChannelID, ServerID: item.ServerID, RepoID: item.RepoID,
			Repository: firstNonBlank(item.RepoDisplayName, item.RepoID), Address: address,
			State: item.State, SourceRoot: item.SourceRoot, UpdatedAt: item.UpdatedAt,
			RecipientCount: item.RecipientCount, ObjectCount: item.ObjectCount,
			PasswordProtected: item.PasswordProtected, FollowHead: item.FollowHead,
			CanOpen: canOpen, CanRevoke: canOpen && strings.EqualFold(strings.TrimSpace(item.State), "active"),
		})
	}
	sort.SliceStable(result.PublicShares, func(i, j int) bool {
		left, right := result.PublicShares[i], result.PublicShares[j]
		if left.ServerID != right.ServerID {
			return serverProjectionOrder(result.Servers, left.ServerID) < serverProjectionOrder(result.Servers, right.ServerID)
		}
		leftActive, rightActive := strings.EqualFold(left.State, "active"), strings.EqualFold(right.State, "active")
		if leftActive != rightActive {
			return leftActive
		}
		if left.UpdatedAt != right.UpdatedAt {
			return left.UpdatedAt > right.UpdatedAt
		}
		return left.ChannelID < right.ChannelID
	})
	if vm.Update != nil {
		result.Update = &UpdateProjection{
			State: vm.Update.State, Channel: vm.Update.Channel, CurrentVersion: vm.Update.CurrentVersion,
			AvailableVersion: vm.Update.AvailableVersion, Summary: vm.Update.Summary,
			RestartRequired: vm.Update.RestartRequired,
			Download:        vm.Update.Download, DownloadedBytes: vm.Update.DownloadedBytes, DownloadTotal: vm.Update.DownloadTotal,
		}
	}
	return result
}

// projectServerHealth gives the header indicator one narrow meaning: whether
// this server's view lane is currently verified. Historical repository errors
// and unread notices belong to their own surfaces and must not turn a healthy
// connection into a flashing alarm.
func projectServerHealth(vm guiapp.ViewModel, server guiapp.ServerViewModel) string {
	if !vm.Connected {
		return "daemon_offline"
	}
	unverified := strings.TrimSpace(server.ViewSyncedAt) == "" && server.ViewSyncFailures == 0 && strings.TrimSpace(server.ViewSyncError) == ""
	if unverified {
		return "server_unverified"
	}
	if server.ViewSyncFailures > 0 || strings.TrimSpace(server.ViewSyncError) != "" {
		return "server_unavailable"
	}
	if vm.Stale {
		return "refreshing"
	}
	return "current"
}

func projectFreshness(vm guiapp.ViewModel) FreshnessProjection {
	if !vm.Connected {
		return FreshnessProjection{State: "daemon_offline"}
	}
	type candidate struct {
		server     guiapp.ServerViewModel
		unverified bool
	}
	stale := make([]candidate, 0)
	for _, server := range vm.Servers {
		unverified := strings.TrimSpace(server.ViewSyncedAt) == "" && server.ViewSyncFailures == 0 && strings.TrimSpace(server.ViewSyncError) == ""
		if unverified || server.ViewSyncFailures > 0 || strings.TrimSpace(server.ViewSyncError) != "" {
			stale = append(stale, candidate{server: server, unverified: unverified})
		}
	}
	if len(stale) > 0 {
		first := stale[0]
		state := "server_unavailable"
		if first.unverified {
			state = "server_unverified"
		}
		return FreshnessProjection{
			State:      state,
			ServerName: firstNonBlank(first.server.DisplayName, first.server.ID),
			// The last time the server confirmed the data, not when it generated
			// the view: an unchanged view is generated rarely, and "data from
			// 27 hours ago" after a two-minute outage read as long-stale data
			// (owner's report, 2026-09-24).
			Since:             firstNonBlank(first.server.ViewSyncedAt, first.server.ViewGeneratedAt),
			Reason:            first.server.ViewSyncError,
			AdditionalServers: len(stale) - 1,
		}
	}
	if vm.Stale {
		return FreshnessProjection{State: "refreshing"}
	}
	return FreshnessProjection{State: "current"}
}

func projectReservationAvailability(vm guiapp.ViewModel) ReservationAvailabilityProjection {
	result := ReservationAvailabilityProjection{
		State:       "complete",
		Unavailable: []ServerReferenceProjection{},
		Offline:     []ServerReferenceProjection{},
		Stale:       []ServerReferenceProjection{},
	}
	if !vm.Connected {
		result.State = "daemon_offline"
		return result
	}
	for _, server := range vm.Servers {
		ref := ServerReferenceProjection{ID: server.ID, DisplayName: firstNonBlank(server.DisplayName, server.ID)}
		switch {
		case !server.ReservationsKnown || server.ReservationProjection == string(contract.ReservationSourceUnknown):
			result.Unavailable = append(result.Unavailable, ref)
		case server.ReservationProjection == string(contract.ReservationSourceOffline):
			result.Offline = append(result.Offline, ref)
		case server.ReservationProjection == string(contract.ReservationSourceStale):
			result.Stale = append(result.Stale, ref)
		}
	}
	if len(result.Unavailable) > 0 {
		result.State = "partial"
	}
	return result
}

func lockReleaseKey(serverID, repoID, path, token string) string {
	return serverID + "\x00" + repoID + "\x00" + path + "\x00" + token
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func projectedRepoBelongsToServer(vm guiapp.ViewModel, repoID, serverID string) bool {
	for _, repo := range vm.Repos {
		if repo.ID == repoID && repo.ServerID == serverID && !repo.ServerDeleted {
			return true
		}
	}
	return false
}

func serverProjectionOrder(servers []ServerProjection, serverID string) int {
	for index, server := range servers {
		if server.ID == serverID {
			return index
		}
	}
	return len(servers)
}

// unportableNames converts the model list into its projection. It returns nil
// for an empty list so the field disappears from the payload entirely: a
// repository with nothing to fix must not carry an empty section.
func unportableNames(names []contract.UnportableName) []UnportableNameProjection {
	if len(names) == 0 {
		return nil
	}
	out := make([]UnportableNameProjection, 0, len(names))
	for _, name := range names {
		out = append(out, UnportableNameProjection{Path: name.Path, Kind: name.Kind, Detail: name.Detail})
	}
	return out
}

func currentReconcileProgress(progress *contract.ReconcileProgress, fresh bool) *contract.ReconcileProgress {
	if !fresh || progress == nil || progress.Done < 0 || progress.Total < progress.Done || (progress.Phase != "planning" && progress.Phase != "adopting") {
		return nil
	}
	copy := *progress
	return &copy
}

func currentWorkingCopyRecovery(status *contract.WorkingCopyRecoveryStatus, fresh bool) *contract.WorkingCopyRecoveryStatus {
	if status == nil {
		return nil
	}
	copy := *status
	copy.Retained = append([]contract.WorkingCopyRetainedFile(nil), status.Retained...)
	if !fresh {
		copy.Phase = "waiting"
	}
	return &copy
}

func publishField(progress *contract.PublishProgress, field string) int {
	if progress == nil {
		return 0
	}
	if field == "files_done" {
		return progress.FilesDone
	}
	return progress.FilesTotal
}

func publishBytes(progress *contract.PublishProgress, total bool) int64 {
	if progress == nil {
		return 0
	}
	if total {
		return progress.BytesTotal
	}
	return progress.BytesSent
}
