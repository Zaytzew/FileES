package contract

// Repo state constants — closed set; GUI must render unknown states via a safe
// fallback view rather than crashing (§8, §17 criterion 9).
const (
	StateInitializing        = "initializing"
	StateBaselining          = "baselining"
	StateActive              = "active"
	StatePaused              = "paused"
	StateOffline             = "offline"
	StateInteractionRequired = "interaction_required"
	StateDegraded            = "degraded"
	StateStopping            = "stopping"
	StateUnattached          = "unattached"
	StateDisabled            = "disabled"
	StateRevoked             = "revoked"
	StatePolicyPending       = "policy_pending"
	StateAttaching           = "attaching"
	StateAttachmentError     = "attachment_error"
)

// Connectivity values for RepoStatus.Connectivity.
const (
	ConnOnline  = "online"
	ConnOffline = "offline"
)

const (
	AccessReadWrite    = "rw"
	AccessReadOnly     = "r"
	ClientRoleNormal   = "normal"
	ClientRoleReadOnly = "ro"
)

// Decision state values.
const (
	DecisionPending  = "pending"
	DecisionResolved = "resolved"
	DecisionExpired  = "expired"
)

// RepoStatus is the full snapshot returned by CmdRepoStatus (§8).
// It contains everything a GUI needs to render the repo view without reading
// any .filees private files directly.
// Editing policies as they cross the IPC boundary. The default is the empty
// string on this contract too, for the same reason it is on the projection:
// absence is what keeps it invisible to anything that does not know the field.
const (
	EditingFree         = ""
	EditingLockRequired = "lock_required"
)

// WorkingCopyRecoveryStatus describes a local unfinished SVN operation,
// independently of pending uploads and repository HEAD. No guessed counters.
type WorkingCopyRecoveryStatus struct {
	Phase  string `json:"phase"` // running | waiting | blocked | decision_required
	Detail string `json:"detail,omitempty"`
	// A bounded diagnostic inventory, not a resolution plan or deletion consent.
	Revision      int64                     `json:"revision,omitempty"`
	RetainedTotal int                       `json:"retained_total,omitempty"`
	Retained      []WorkingCopyRetainedFile `json:"retained,omitempty"`
}

type WorkingCopyRetainedFile struct {
	Path   string `json:"path"`
	Reason string `json:"reason"` // remote_deleted | remote_changed | unverified
}

type RepoStatus struct {
	SyncPause            RepoPauseStatus            `json:"sync_pause"`
	ChangeStorm          *ChangeStormStatus         `json:"change_storm,omitempty"`
	WorkingCopyRecovery  *WorkingCopyRecoveryStatus `json:"working_copy_recovery,omitempty"`
	AnchorRuntime        *AnchorRuntimeStatus       `json:"anchor_runtime,omitempty"`
	Conversion           *WCConversionStatus        `json:"conversion,omitempty"`
	AnchorDownloadBlocks []AnchorDownloadBlock      `json:"anchor_download_blocks,omitempty"`
	AnchorDamage         *AnchorDamage              `json:"anchor_damage,omitempty"`
	// Current local uncertainty, not historical log errors. Empty after recovery.
	PassportIssues   []PassportIssue `json:"passport_issues,omitempty"`
	RepoID           string          `json:"repo_id"`
	ServerID         string          `json:"server_id"`
	DisplayName      string          `json:"display_name"`
	Attached         bool            `json:"attached"`
	Access           string          `json:"access"`
	OwnerRealmID     string          `json:"owner_realm_id,omitempty"`
	AttachmentPolicy string          `json:"attachment_policy"`
	// EditingPolicy is empty for the default and "lock_required" when this
	// repository works through edit passports. Every client needs it, not just
	// the owner: without it a read-only file is unexplained, which is exactly
	// the silent state the concept requires the UI to replace with a reason.
	EditingPolicy        string       `json:"editing_policy,omitempty"`
	State                string       `json:"state"`        // one of the State* constants
	Connectivity         string       `json:"connectivity"` // ConnOnline | ConnOffline
	LocalRevision        int64        `json:"local_revision"`
	HeadRevision         int64        `json:"head_revision"`
	WorkingCopyBytes     int64        `json:"working_copy_bytes,omitempty"`
	WorkingCopySizeKnown bool         `json:"working_copy_size_known,omitempty"`
	Pending              PendingStats `json:"pending"`
	Conflicts            int          `json:"conflicts"`
	CaseRenamePending    bool         `json:"case_rename_pending,omitempty"`
	// UnportableNames lists objects FileES declines to take under control
	// because their names cannot exist unchanged on every platform this
	// repository is used from. It is derived from the working copy on each
	// sweep, never remembered, so it cannot drift from what is on disk.
	UnportableNames  []UnportableName `json:"unportable_names,omitempty"`
	LastSyncAt       string           `json:"last_sync_at,omitempty"`   // RFC3339; empty if never synced
	LastCommitAt     string           `json:"last_commit_at,omitempty"` // SVN date of local_revision; unknown is empty, never receipt time.
	CurrentOperation *string          `json:"current_operation"`        // null or short description
	Cycle            CycleStatus      `json:"cycle"`
	// PublishProgress is the publication running right now, reported by the
	// native commit while it sends (filees-svn commit --progress); nil when
	// nothing is being published or the helper cannot report.
	PublishProgress        *PublishProgress   `json:"publish_progress,omitempty"`
	ReconcileProgress      *ReconcileProgress `json:"reconcile_progress,omitempty"`
	Recovery               RecoveryStats      `json:"recovery"`
	CommitRecoveryRequired bool               `json:"commit_recovery_required,omitempty"`
	// Purpose is empty for a normal share. upload_shelf is the Upload Channel
	// delivery repository; upload_trash is the realm-wide reject quarantine.
	Purpose      string `json:"purpose,omitempty"`
	ParentRepoID string `json:"parent_repo_id,omitempty"`
	// Sparse: attached, but holding only paths chosen in the unattached
	// browser. The interface must not present it as the whole folder.
	Sparse bool `json:"sparse,omitempty"`
}

// ChangeStormStatus is an automatic per-folder scheduling hold, not an error,
// connectivity claim or authority to resume a manual/recovery pause.
type ChangeStormStatus struct {
	Phase         string `json:"phase"` // collecting | settling
	Since         string `json:"since"`
	Changes       int    `json:"changes"`
	QuietScans    int    `json:"quiet_scans"`
	PendingEvents int    `json:"pending_events"`
	Detail        string `json:"detail,omitempty"`
}

// AnchorRuntimeStatus is Windows-provider readiness, independent of SVN
// connectivity. Since dates the current phase, not a progress estimate.
// Failed remains visible during automatic retries until a connection succeeds.
type AnchorRuntimeStatus struct {
	Phase  string `json:"phase"`            // preparing | connecting | refreshing | ready | failed
	Since  string `json:"since"`            // RFC3339Nano
	Detail string `json:"detail,omitempty"` // diagnostic only, never an action token
}

// PublishProgress measures one running publication. FilesTotal and BytesTotal
// are the batch as queued; FilesDone counts files whose content has been sent
// and BytesSent what the connection has moved (protocol included, so it can
// run slightly ahead of BytesTotal and is capped there by the sender).
type PublishProgress struct {
	FilesDone  int    `json:"files_done"`
	FilesTotal int    `json:"files_total"`
	BytesSent  int64  `json:"bytes_sent"`
	BytesTotal int64  `json:"bytes_total"`
	StartedAt  string `json:"started_at"`
}

// ReconcileProgress counts confirmed metadata adoptions, not uploaded files.
// Planning has no known total. A full count is not a publication receipt.
type ReconcileProgress struct {
	Phase string `json:"phase"` // planning or adopting
	Done  int    `json:"done"`
	Total int    `json:"total"`
}

// UnportableName is one refused object. Kind is a stable token
// (case_collision, reserved_device, ...) and Detail is what that kind names -
// the colliding sibling, or the offending character. No translated sentence
// crosses this boundary; the wording belongs to whoever shows it.
type UnportableName struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Detail string `json:"detail,omitempty"`
}

type PassportIssue struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Since   string `json:"since"`
	Phase   string `json:"phase"`
	Code    string `json:"code"`
	Message string `json:"message"` // errcat key, not stderr or a translated sentence
}

const (
	RepoPurposeNone        = ""
	RepoPurposeUploadShelf = "upload_shelf"
	RepoPurposeUploadTrash = "upload_trash"
)

const (
	CycleWaiting = "waiting"
	CycleRunning = "running"
	CycleStopped = "stopped"
)

// CycleStatus is the daemon-owned schedule of one repository runtime. The GUI
// may turn NextTickAt into a countdown, but must not treat elapsed wall time as
// proof that an action's effect is already present in a snapshot.
type CycleStatus struct {
	ID         uint64 `json:"cycle_id"`
	Phase      string `json:"phase,omitempty"`
	LastTickAt string `json:"last_tick_at,omitempty"`
	NextTickAt string `json:"next_tick_at,omitempty"`
}

// RecoveryStats is a point-in-time diagnostic snapshot of the commit
// service's crash-recovery counters — how much of its work since daemon
// start was resuming or de-duplicating rather than new commits. It has no
// bearing on repo state or user-facing decisions; support/debugging only.
type RecoveryStats struct {
	CacheResumed    int64 `json:"cache_resumed"`
	AlreadyAccepted int64 `json:"already_accepted"`
	CommitBatches   int64 `json:"commit_batches"`
}

// PendingStats summarises changes waiting to be committed.
type PendingStats struct {
	Added    int `json:"added"`
	Modified int `json:"modified"`
	Deleted  int `json:"deleted"`
	// Renamed and RenameUncertain were missing while their bytes were counted,
	// so a stalled working copy projected "nothing pending" over a non-zero
	// size (NATIVE-PENDING-PROJECTION, measured 2026-09-08 on a live daemon:
	// added/modified/deleted all 0, total_bytes 41, publication held).
	//
	// They are separate fields rather than one because they mean different
	// things to the person reading them. A rename is queued work. A rename
	// whose ancestry could not be confirmed is work that is NOT going to
	// publish until something changes - counting it as ordinary queue depth
	// would say "soon" about something that is stuck.
	Renamed         int   `json:"renamed"`
	RenameUncertain int   `json:"rename_uncertain"`
	TotalBytes      int64 `json:"total_bytes"`
}

// Decision represents a pending user interaction created by the daemon (§10).
// The daemon records it persistently so GUI reconnect sees it via CmdConflictList.
type Decision struct {
	DecisionID string   `json:"decision_id"`
	Type       string   `json:"type"` // e.g. "conflict_resolution"
	RepoID     string   `json:"repo_id"`
	Path       string   `json:"path,omitempty"`
	Options    []string `json:"options"` // exact choices the GUI presents
	Default    string   `json:"default"` // safe choice if user dismisses
	State      string   `json:"state"`   // DecisionPending | DecisionResolved | DecisionExpired
}
