package tray

// IntentKind identifies a user action emitted by the tray. Platform and app
// composition layers decide how to execute it.
type IntentKind string

const (
	IntentOpenFolder            IntentKind = "open_folder"
	IntentLock                  IntentKind = "lock"
	IntentUnlock                IntentKind = "unlock"
	IntentReleaseReservation    IntentKind = "release_reservation"
	IntentRequestLockRelease    IntentKind = "request_lock_release"
	IntentDismissLockRelease    IntentKind = "dismiss_lock_release"
	IntentAcceptLockRelease     IntentKind = "accept_lock_release"
	IntentReconnect             IntentKind = "reconnect"
	IntentActivate              IntentKind = "activate"
	IntentActivateDemo          IntentKind = "activate_demo"
	IntentSetRealmAlias         IntentKind = "set_realm_alias"
	IntentServerInfo            IntentKind = "server_info"
	IntentSettings              IntentKind = "settings"
	IntentResolveIntents        IntentKind = "resolve_intents"
	IntentReviewConflicts       IntentKind = "review_conflicts"
	IntentResolveCommitRecovery IntentKind = "resolve_commit_recovery"
	IntentRecoveries            IntentKind = "recoveries"
	IntentDownloadRecovery      IntentKind = "download_recovery"
	IntentDismissRecovery       IntentKind = "dismiss_recovery"
	// Resumes a repository deletion stopped on an error (server deletion,
	// archive issuance or local cleanup) from its row.
	IntentRetryLifecycle IntentKind = "retry_lifecycle"
	// Makes a folder the Explorer anchor of a repository without a copy here
	// (Windows builds with the Cloud Files API; owner, 2026-09-28).
	IntentCreateAnchor IntentKind = "create_anchor"
	// Removes entries of a virtual folder whose cloud metadata Windows cannot
	// read; needs administrator rights and asks first (owner, 2026-10-08).
	IntentRepairAnchor     IntentKind = "repair_anchor"
	IntentJournal          IntentKind = "journal"
	IntentReservations     IntentKind = "reservations"
	IntentCreateRepository IntentKind = "create_repository"
	// Explorer gestures carry a selected folder, never a server-side command.
	IntentExplorerAdd        IntentKind = "explorer_add"
	IntentExplorerDetach     IntentKind = "explorer_detach"
	IntentAttachRepository   IntentKind = "attach_repository"
	IntentRenameUnportable   IntentKind = "rename_unportable"
	IntentPairMobileDevice   IntentKind = "pair_mobile_device"
	IntentUpdatePlan         IntentKind = "update_plan"
	IntentUpdateApply        IntentKind = "update_apply"
	IntentDetachRepository   IntentKind = "detach_repository"
	IntentDeleteRepository   IntentKind = "delete_repository"
	IntentDetachServer       IntentKind = "detach_server"
	IntentRestartFileES      IntentKind = "restart_filees"
	IntentShutdownFileES     IntentKind = "shutdown_filees"
	IntentPauseSync          IntentKind = "pause_sync"
	IntentResumeSync         IntentKind = "resume_sync"
	IntentPauseRepository    IntentKind = "pause_repository"
	IntentResumeRepository   IntentKind = "resume_repository"
	IntentPublish            IntentKind = "publish"
	IntentAckNotice          IntentKind = "ack_notice"
	IntentManagePublicShares IntentKind = "manage_public_shares"
	IntentRevokePublicShare  IntentKind = "revoke_public_share"
	IntentRevokePublicShares IntentKind = "revoke_public_shares"
	IntentLocateFolder       IntentKind = "locate_folder"
	IntentReviewQuarantine   IntentKind = "review_quarantine"
	IntentBrowseShelf        IntentKind = "browse_shelf"
	// IntentBrowseHistory opens Wehikuł czasu; an empty RepoID asks the window
	// to offer a choice among the owner's repositories.
	IntentBrowseHistory IntentKind = "browse_history"
)

// Intent contains no engine object and is safe to pass across the GUI boundary.
type Intent struct {
	ActionID             string
	Kind                 IntentKind
	NoticeID             string
	RepoID               string
	ServerID             string
	ReservationID        string
	LockReleaseRequestID string
	RecoveryOperationID  string
	ChannelID            string
	ChannelIDs           []string
	// Path is the object a portable-name refusal is about. The new name is
	// not carried here: it is asked for at the moment of acting, so nothing
	// stale can be submitted on the person's behalf.
	Path string
}
