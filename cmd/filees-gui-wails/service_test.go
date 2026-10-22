package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	guiapp "filees/internal/gui/app"
	"filees/internal/gui/journal"
	"filees/internal/gui/tray"
	"filees/pkg/clientview"
	contract "filees/pkg/contract/v1"
	"filees/pkg/realmbranding"
)

type brandingClientStub struct{}

func TestProjectIncrementalQueueWithoutFreshMutationAuthority(t *testing.T) {
	vm := guiapp.ViewModel{Connected: true, Stale: true,
		QueueScan:    &guiapp.QueueScan{Observed: 1, Total: 60, Files: 2, Bytes: 30},
		Capabilities: map[string]bool{contract.CapRepoPublish: true},
		Repos:        []guiapp.RepoViewModel{{ID: "a", ServerID: "lab", Attached: true, Access: "rw", State: contract.StateActive}},
	}
	snapshot := projectViewModel(vm, journal.Texts{})
	raw, err := json.Marshal(snapshot)
	if err != nil || !strings.Contains(string(raw), `"queue_scan":{"observed":1,"total":60,"files":2,"bytes":30}`) {
		t.Fatalf("incremental header missing: %s %v", raw, err)
	}
	if !snapshot.Stale || snapshot.Repositories[0].CanPublish {
		t.Fatal("partial progress granted mutation authority")
	}
}

func TestLocalCopyDuringStartupIsOpenableButCannotMutate(t *testing.T) {
	vm := guiapp.ViewModel{Connected: true, Capabilities: map[string]bool{contract.CapRepoPublish: true, contract.CapRepoLock: true, contract.CapRepoAttachIntent: true, contract.CapRepoAttachApprove: true},
		Repos: []guiapp.RepoViewModel{{ID: "repo", ServerID: "office", LocalPath: "/local", Access: "rw", State: contract.StateInitializing,
			LocalCopy: &contract.LocalCopySummary{Path: "/local", Presence: "present", Kind: "virtual", Lifecycle: "attached"}}}}
	row := projectViewModel(vm, journal.Texts{}).Repositories[0]
	if !row.CanOpen || row.CanPublish || row.CanLock || row.CanAttach || row.CanCreateAnchor || row.LocalProvisioning || row.LocalCopyKind != "virtual" {
		t.Fatalf("local copy UI grants mutation or import: %+v", row)
	}
	for _, kind := range []tray.IntentKind{tray.IntentPublish, tray.IntentLock, tray.IntentAttachRepository, tray.IntentCreateAnchor} {
		if _, ok := translateAction(vm, ActionRequest{Kind: string(kind), RepoID: "repo"}); ok {
			t.Fatalf("startup allows %s", kind)
		}
	}
	if _, ok := translateAction(vm, ActionRequest{Kind: string(tray.IntentOpenFolder), RepoID: "repo"}); !ok {
		t.Fatal("known local folder requires server/runtime")
	}
	vm.Servers = []guiapp.ServerViewModel{{ID: "office", ViewSyncFailures: 1, ViewSyncError: "unreachable"}}
	row = projectViewModel(vm, journal.Texts{}).Repositories[0]
	if !row.CanOpen || !row.LocalCopyWaitingConnection {
		t.Fatalf("failed server check masked a local copy: %+v", row)
	}
}

func (brandingClientStub) RealmPublicBranding(context.Context, string) (*contract.RealmPublicBrandingResult, error) {
	return &contract.RealmPublicBrandingResult{Branding: realmbranding.Default()}, nil
}

func (brandingClientStub) RealmSetPublicBranding(_ context.Context, _ string, branding realmbranding.Branding) (*contract.RealmPublicBrandingResult, error) {
	return &contract.RealmPublicBrandingResult{Branding: branding}, nil
}

func TestProjectViewModelKeepsRendererOnPresentationBoundary(t *testing.T) {
	operation := "commit"
	refreshed := time.Date(2026, 8, 23, 10, 0, 0, 0, time.UTC)
	vm := guiapp.ViewModel{
		MemorySafety: &contract.MemorySafetyStatus{Phase: "draining", PrivateBytes: 1234},
		Connected:    true, DaemonState: "running", UptimeSec: 42,
		LastRefresh: refreshed, Icon: guiapp.IconBusy,
		Capabilities: map[string]bool{"repo.status": true, "ignored": false, "repo.list": true, contract.CapRepoPublish: true, contract.CapNoticeAck: true},
		Repos: []guiapp.RepoViewModel{{
			ID: "repo-1", ServerID: "server-1", DisplayName: "Projekt",
			LocalPath: `E:\Projekt`, Attached: true, Access: contract.AccessReadWrite,
			State: contract.StateActive, Connectivity: contract.ConnOnline,
			LocalRev: 7, HeadRev: 8, CurrentOp: &operation,
			WorkingCopyBytes: 8192, WorkingCopySizeKnown: true,
			CommitRecoveryRequired: true,
			Pending:                contract.PendingStats{Added: 1, Modified: 2, Deleted: 3, TotalBytes: 4096},
		}},
		Servers: []guiapp.ServerViewModel{{ID: "server-1", DisplayName: "Spot"}},
		Notices: []guiapp.NoticeViewModel{{ID: "notice-1", RepoID: "repo-1", Revision: 8, Title: "Wydanie r8", CreatedAt: refreshed.Format(time.RFC3339)}},
	}

	got := projectViewModel(vm, journal.Texts{})
	if got.MemorySafety == nil || got.MemorySafety.Phase != "draining" || got.MemorySafety.PrivateBytes != 1234 {
		t.Fatal("memory safety projection lost")
	}
	if !got.Connected || got.IconState != "busy" || got.LastRefresh != "2026-08-23T10:00:00Z" {
		t.Fatalf("unexpected top-level projection: %+v", got)
	}
	if !reflect.DeepEqual(got.Capabilities, []string{"notice.ack", "repo.list", "repo.publish", "repo.status"}) {
		t.Fatalf("capabilities = %#v", got.Capabilities)
	}
	if len(got.Repositories) != 1 {
		t.Fatalf("repositories = %#v", got.Repositories)
	}
	repo := got.Repositories[0]
	if repo.PendingFiles != 6 || repo.PendingBytes != 4096 || repo.WorkingCopyBytes != 8192 || !repo.WorkingCopySizeKnown || repo.CurrentOperation != "commit" || repo.DisplayState != "busy" || !repo.CanPublish || !repo.CommitRecoveryRequired {
		t.Fatalf("repository projection = %+v", repo)
	}
	if len(got.Notices) != 1 || !got.Notices[0].CanAck || got.Notices[0].Revision != 8 || got.Notices[0].Title != "Wydanie r8" {
		t.Fatalf("shout projection = %+v", got.Notices)
	}
}

func TestUploadShelfDoesNotOfferOrdinaryMutatingActions(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true,
		Capabilities: map[string]bool{
			contract.CapRepoAttachIntent: true, contract.CapRepoLock: true,
			contract.CapRepoUnlock: true, contract.CapRepoPublish: true,
		},
		Repos: []guiapp.RepoViewModel{{
			ID: "shelf", ServerID: "spot", Purpose: clientview.PurposeUploadShelf,
			LocalPath: `E:\shelf`, Attached: true, Access: contract.AccessReadWrite,
			State: contract.StateActive, Connectivity: contract.ConnOnline,
			ReservationCount: 1,
		}},
	}
	projected := projectViewModel(vm, journal.Texts{})
	if len(projected.Repositories) != 1 || projected.Repositories[0].CanAttach || projected.Repositories[0].CanLock || projected.Repositories[0].CanUnlock || projected.Repositories[0].CanPublish {
		t.Fatalf("shelf gained ordinary actions: %+v", projected.Repositories)
	}
	for _, action := range []string{string(tray.IntentLock), string(tray.IntentUnlock), string(tray.IntentPublish)} {
		if _, allowed := translateAction(vm, ActionRequest{Kind: action, RepoID: "shelf", ServerID: "spot"}); allowed {
			t.Fatalf("shelf action %s passed the host gate", action)
		}
	}
}

func TestProjectViewModelMarksInitialCommitAsLocalProvisioning(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true,
		Servers:   []guiapp.ServerViewModel{{ID: "office", RealmID: "mine"}},
		Repos: []guiapp.RepoViewModel{{
			ID: "creating", ServerID: "office", DisplayName: "KRAŃCOWA-PŁOŃSK",
			LocalPath: `D:\ATMPROJEKT\KRAŃCOWA-PŁOŃSK`, OwnerRealmID: "mine",
			AttachmentPolicy: "optional", State: contract.StateInitializing,
		}},
	}

	got := projectViewModel(vm, journal.Texts{})
	if len(got.Repositories) != 1 {
		t.Fatalf("repositories = %#v", got.Repositories)
	}
	repo := got.Repositories[0]
	if repo.Attached || !repo.LocalProvisioning || repo.DisplayState != "initializing" || repo.CanAttach || repo.CanOpen || repo.CanPublish {
		t.Fatalf("initial commit projection = %+v", repo)
	}
}

func TestRestoredPublicSharesAreVisibleButDoNotEnableMutations(t *testing.T) {
	vm := guiapp.ViewModel{Connected: true, PublicSharesKnown: true, PublicSharesLoading: true, PublicSharesStale: true,
		Capabilities: map[string]bool{contract.CapRepoPublicShareList: true, contract.CapRepoPublicShareUpdate: true, contract.CapRepoPublicShareRevoke: true},
		Repos:        []guiapp.RepoViewModel{{ID: "docs", ServerID: "spot"}},
		PublicShares: []guiapp.PublicShareViewModel{{ChannelID: "saved", ServerID: "spot", RepoID: "docs", State: "active", Stale: true}},
	}
	got := projectViewModel(vm, journal.Texts{})
	if !got.PublicSharesKnown || !got.PublicSharesLoading || !got.PublicSharesStale || len(got.PublicShares) != 1 || got.PublicShares[0].CanOpen || got.PublicShares[0].CanRevoke {
		t.Fatalf("restored: %+v", got)
	}
	for _, kind := range []tray.IntentKind{tray.IntentManagePublicShares, tray.IntentRevokePublicShare, tray.IntentRevokePublicShares} {
		if _, ok := translateAction(vm, ActionRequest{Kind: string(kind), ServerID: "spot", RepoID: "docs", ChannelID: "saved", ChannelIDs: []string{"saved"}}); ok {
			t.Fatalf("cached row authorized %s", kind)
		}
	}
}

func TestProjectViewModelBuildsAggregatePublicShareCardAndClosedSetIntents(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true,
		Capabilities: map[string]bool{
			contract.CapRepoPublicShareList: true, contract.CapRepoPublicShareCreate: true,
			contract.CapRepoPublicShareUpdate: true, contract.CapRepoPublicShareRevoke: true,
			contract.CapRepoPublicShareDelete: true,
		},
		Servers:           []guiapp.ServerViewModel{{ID: "spot", DisplayName: "Spot"}},
		Repos:             []guiapp.RepoViewModel{{ID: "docs", ServerID: "spot", DisplayName: "Dokumenty"}},
		PublicSharesKnown: true,
		PublicShares: []guiapp.PublicShareViewModel{
			{ChannelID: "old", ServerID: "spot", RepoID: "docs", Alias: "acme", Slug: "old", State: "revoked", UpdatedAt: "2026-08-29T09:00:00Z"},
			{ChannelID: "live", ServerID: "spot", RepoID: "docs", RepoDisplayName: "Dokumenty", Alias: "acme", Slug: "release", State: "active", UpdatedAt: "2026-08-29T08:00:00Z", RecipientCount: 2, ObjectCount: 7, PasswordProtected: true, FollowHead: true},
		},
	}

	got := projectViewModel(vm, journal.Texts{})
	if !got.PublicSharesKnown || len(got.PublicShares) != 2 || got.PublicShares[0].ChannelID != "live" {
		t.Fatalf("public share projection = %#v", got.PublicShares)
	}
	live := got.PublicShares[0]
	if live.Address != "acme/release" || live.Repository != "Dokumenty" || !live.CanOpen || !live.CanRevoke || !live.FollowHead || live.ObjectCount != 7 {
		t.Fatalf("active share projection = %#v", live)
	}
	intent, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentManagePublicShares), ServerID: "spot", RepoID: "docs", ChannelID: "live"})
	if !allowed || intent.Kind != tray.IntentManagePublicShares || intent.ChannelID != "live" {
		t.Fatalf("manage intent = %#v allowed=%v", intent, allowed)
	}
	intent, allowed = translateAction(vm, ActionRequest{Kind: string(tray.IntentRevokePublicShare), ServerID: "spot", RepoID: "docs", ChannelID: "live"})
	if !allowed || intent.Kind != tray.IntentRevokePublicShare || intent.ChannelID != "live" {
		t.Fatalf("revoke intent = %#v allowed=%v", intent, allowed)
	}
	if _, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentRevokePublicShare), ServerID: "spot", RepoID: "docs", ChannelID: "old"}); allowed {
		t.Fatal("revoked public share accepted another revoke")
	}
	if _, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentManagePublicShares), ServerID: "spot", RepoID: "docs", ChannelID: "forged"}); allowed {
		t.Fatal("unprojected public share accepted")
	}
	intent, allowed = translateAction(vm, ActionRequest{Kind: string(tray.IntentRevokePublicShares), ServerID: "spot", ChannelIDs: []string{"live", "live"}})
	if !allowed || intent.Kind != tray.IntentRevokePublicShares || !reflect.DeepEqual(intent.ChannelIDs, []string{"live"}) {
		t.Fatalf("bulk revoke intent = %#v allowed=%v", intent, allowed)
	}
	if _, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentRevokePublicShares), ServerID: "spot", ChannelIDs: []string{"live", "old"}}); allowed {
		t.Fatal("bulk revoke accepted inactive share")
	}
}

func TestProjectViewModelClassifiesOwnershipWithoutExposingRealmIDs(t *testing.T) {
	vm := guiapp.ViewModel{
		Servers: []guiapp.ServerViewModel{{ID: "server", RealmID: "realm-local"}},
		Repos: []guiapp.RepoViewModel{
			{ID: "own", ServerID: "server", OwnerRealmID: "realm-local"},
			{ID: "guest", ServerID: "server", OwnerRealmID: "realm-foreign"},
			{ID: "unknown", ServerID: "server"},
		},
	}
	got := projectViewModel(vm, journal.Texts{})
	if got.Repositories[0].Ownership != "owned" || got.Repositories[1].Ownership != "guest" || got.Repositories[2].Ownership != "unclassified" {
		t.Fatalf("ownership projection = %#v", got.Repositories)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "realm-local") || strings.Contains(string(encoded), "realm-foreign") {
		t.Fatalf("raw realm IDs leaked into renderer JSON: %s", encoded)
	}
}

func TestQuarantineProjectionAndDirectIntentRemainOwnerScoped(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true,
		Capabilities: map[string]bool{
			contract.CapRepoQuarantineList: true, contract.CapRepoQuarantineHide: true, contract.CapRepoQuarantineFetch: true,
		},
		Servers: []guiapp.ServerViewModel{{ID: "spot", RealmID: "realm-own"}},
		Repos: []guiapp.RepoViewModel{
			{ID: "own-trash", ServerID: "spot", OwnerRealmID: "realm-own", Purpose: clientview.PurposeUploadTrash},
			{ID: "guest-trash", ServerID: "spot", OwnerRealmID: "realm-guest", Purpose: clientview.PurposeUploadTrash},
			{ID: "ordinary", ServerID: "spot", OwnerRealmID: "realm-own"},
		},
	}
	projected := projectViewModel(vm, journal.Texts{})
	if !projected.Repositories[0].CanReviewQuarantine || projected.Repositories[1].CanReviewQuarantine || projected.Repositories[2].CanReviewQuarantine {
		t.Fatalf("quarantine action projection = %+v", projected.Repositories)
	}
	intent, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentReviewQuarantine), RepoID: "own-trash"})
	if !allowed || intent.Kind != tray.IntentReviewQuarantine || intent.ServerID != "spot" || intent.RepoID != "own-trash" {
		t.Fatalf("direct quarantine intent = %+v allowed=%v", intent, allowed)
	}
	for _, repoID := range []string{"guest-trash", "ordinary"} {
		if _, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentReviewQuarantine), RepoID: repoID}); allowed {
			t.Fatalf("direct quarantine intent accepted %s", repoID)
		}
	}
	delete(vm.Capabilities, contract.CapRepoQuarantineFetch)
	if _, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentReviewQuarantine), RepoID: "own-trash"}); allowed {
		t.Fatal("direct quarantine intent accepted an incomplete capability set")
	}
}

func TestDeletedRepositoryProjectsRetentionAndRecoveryIntent(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true, Capabilities: map[string]bool{contract.CapRepoRecoveryDismiss: true},
		Servers: []guiapp.ServerViewModel{{ID: "spot"}},
		Repos: []guiapp.RepoViewModel{{
			ID: "gone", ServerID: "spot", DisplayName: "Archiwum", State: "deleted",
			ServerDeleted: true, LocalCleanupPending: true,
			RetainUntil: "2026-09-22T12:00:00Z", RecoveryOperationID: "delete-op", RecoveryAvailable: true,
		}},
	}
	projected := projectViewModel(vm, journal.Texts{})
	if len(projected.Repositories) != 1 {
		t.Fatalf("repositories=%#v", projected.Repositories)
	}
	repo := projected.Repositories[0]
	if repo.DisplayState != "deleted" || !repo.ServerDeleted || !repo.LocalCleanupPending || !repo.RecoveryAvailable || !repo.CanDismissRecovery || repo.RecoveryOperationID != "delete-op" {
		t.Fatalf("deleted projection=%+v", repo)
	}
	intent, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentDownloadRecovery), RepoID: "gone"})
	if !allowed || intent.Kind != tray.IntentDownloadRecovery || intent.RecoveryOperationID != "delete-op" || intent.ServerID != "spot" {
		t.Fatalf("recovery intent=%+v allowed=%v", intent, allowed)
	}
	dismiss, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentDismissRecovery), RepoID: "gone"})
	if !allowed || dismiss.Kind != tray.IntentDismissRecovery || dismiss.RecoveryOperationID != "delete-op" || dismiss.ServerID != "spot" {
		t.Fatalf("dismiss intent=%+v allowed=%v", dismiss, allowed)
	}
}

// Seam register A12: a deletion stopped while the archive was being issued
// left the row with no action; the retry lived in the folder window, which a
// deleted repository does not open.
func TestStalledDeletionOffersRetryOnItsRow(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true, Capabilities: map[string]bool{contract.CapRepoLifecycleRepair: true},
		Servers: []guiapp.ServerViewModel{{ID: "cloud"}},
		Repos: []guiapp.RepoViewModel{{
			ID: "gone", ServerID: "cloud", DisplayName: "Archiwum", State: "deleted",
			ServerDeleted: true, RecoveryPending: true, CleanupError: "prepare repository archive download: refused",
			LifecycleOperationID: "op-1", CanRetryLifecycle: true,
		}},
	}
	if repo := projectViewModel(vm, journal.Texts{}).Repositories[0]; !repo.CanRetryLifecycle {
		t.Fatalf("stalled deletion projected without its retry: %+v", repo)
	}
	intent, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentRetryLifecycle), RepoID: "gone"})
	if !allowed || intent.Kind != tray.IntentRetryLifecycle || intent.ServerID != "cloud" || intent.RepoID != "gone" {
		t.Fatalf("retry intent=%+v allowed=%v", intent, allowed)
	}
	vm.Repos[0].CanRetryLifecycle = false // running, or nothing to retry
	if _, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentRetryLifecycle), RepoID: "gone"}); allowed {
		t.Fatal("retry accepted without a stalled operation")
	}
	vm.Repos[0].CanRetryLifecycle, vm.Repos[0].ServerDeleted = true, false
	if repo := projectViewModel(vm, journal.Texts{}).Repositories[0]; repo.CanRetryLifecycle {
		t.Fatal("a live repository's retry belongs to its folder window, not the row")
	}
}

func TestPreservedCopyDetachCapabilityAndStateGuards(t *testing.T) {
	vm := guiapp.ViewModel{Connected: true, Capabilities: map[string]bool{contract.CapRepoDetach: true, contract.CapRepoDetachDeletedCopy: true},
		Repos: []guiapp.RepoViewModel{{ID: "copy", ServerID: "lab", ServerDeleted: true, LocalCopyPreserved: true}}}
	check := func(want bool) {
		t.Helper()
		p := projectViewModel(vm, journal.Texts{})
		_, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentDetachRepository), RepoID: "copy"})
		if allowed != want || p.Repositories[0].CanDetachLocalCopy != want {
			t.Fatalf("guard want=%v projection=%+v allowed=%v", want, p.Repositories[0], allowed)
		}
	}
	check(true)
	vm.Repos[0].LocalCleanupPending = true
	check(false)
	vm.Repos[0].LocalCleanupPending = false
	vm.Capabilities[contract.CapRepoDetachDeletedCopy] = false
	check(false)
	vm.Capabilities[contract.CapRepoDetachDeletedCopy] = true
	vm.Stale = true
	check(false)
	vm.Stale = false
	vm.Connected = false
	check(false)
	vm.Connected = true
	vm.Repos[0].ServerDeleted = false
	check(false)
}

func TestGlobalPairingIntentUsesActiveProjectionAsPlaceholder(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected:    true,
		Capabilities: map[string]bool{contract.CapMobilePairingBegin: true},
		Servers:      []guiapp.ServerViewModel{{ID: "spot"}, {ID: "archive"}},
	}
	intent, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentPairMobileDevice)})
	if !allowed || intent.Kind != tray.IntentPairMobileDevice || intent.ServerID != "spot" {
		t.Fatalf("pairing intent=%+v allowed=%v", intent, allowed)
	}
	vm.Stale = true
	if _, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentPairMobileDevice)}); allowed {
		t.Fatal("stale projection allowed mobile pairing")
	}
}

func TestUnattachedStatePillTranslatesToDirectAttach(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true,
		Capabilities: map[string]bool{
			contract.CapRepoAttachIntent:  true,
			contract.CapRepoAttachApprove: true,
		},
		Servers: []guiapp.ServerViewModel{{ID: "spot"}},
		Repos: []guiapp.RepoViewModel{{
			ID: "docs", ServerID: "spot", State: contract.StateUnattached,
		}},
	}
	intent, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentAttachRepository), RepoID: "docs"})
	projected := projectViewModel(vm, journal.Texts{})
	if !allowed || !projected.Repositories[0].CanAttach || intent.Kind != tray.IntentAttachRepository || intent.RepoID != "docs" || intent.ServerID != "spot" {
		t.Fatalf("attach intent=%+v allowed=%v", intent, allowed)
	}
	vm.Repos[0].Attached = true
	vm.Repos[0].LocalPath = "/wc/docs"
	if projectViewModel(vm, journal.Texts{}).Repositories[0].CanAttach {
		t.Fatal("attached repository still projects attach action")
	}
	if _, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentAttachRepository), RepoID: "docs"}); allowed {
		t.Fatal("attached repository accepted direct attach")
	}
}

func TestProjectViewModelOwnsFreshnessAndReservationVerdicts(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true,
		Servers: []guiapp.ServerViewModel{
			{ID: "manual", DisplayName: "Manual", ViewGeneratedAt: "2026-09-01T10:00:00Z", ReservationsKnown: true, ReservationProjection: string(contract.ReservationSourceFresh)},
			{ID: "spot", DisplayName: "Spot", ViewSyncFailures: 2, ViewSyncError: "timeout", ViewGeneratedAt: "2026-09-01T11:00:00Z", ReservationsKnown: true, ReservationProjection: string(contract.ReservationSourceUnknown)},
		},
	}
	got := projectViewModel(vm, journal.Texts{})
	if got.Projection.State != "server_unverified" || got.Projection.ServerName != "Manual" || got.Projection.AdditionalServers != 1 {
		t.Fatalf("freshness projection=%+v", got.Projection)
	}
	if got.Servers[0].Health != "server_unverified" || got.Servers[1].Health != "server_unavailable" {
		t.Fatalf("server health projection=%+v", got.Servers)
	}
	if got.ReservationStatus.State != "partial" || len(got.ReservationStatus.Unavailable) != 1 || got.ReservationStatus.Unavailable[0].ID != "spot" {
		t.Fatalf("reservation availability=%+v", got.ReservationStatus)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, rawField := range []string{"view_sync_failures", "view_sync_error", "view_synced_at", "server_view_produced_at", "reservations_known", "reservation_projection"} {
		if strings.Contains(string(encoded), rawField) {
			t.Fatalf("raw state %q leaked past Wails projection: %s", rawField, encoded)
		}
	}

	vm.Servers[0].ViewSyncedAt = "2026-09-01T12:00:00Z"
	vm.Repos = []guiapp.RepoViewModel{{ID: "manual-docs", ServerID: "manual"}}
	vm.Errors = []guiapp.ErrorViewModel{{RepoID: "manual-docs", Code: "COMMIT-3102"}}
	vm.Notices = []guiapp.NoticeViewModel{{ID: "old-notice", RepoID: "manual-docs", Acked: false}}
	got = projectViewModel(vm, journal.Texts{})
	if got.Projection.State != "server_unavailable" || got.Projection.ServerName != "Spot" || got.Projection.Reason != "timeout" {
		t.Fatalf("failed server projection=%+v", got.Projection)
	}
	if got.Servers[0].Health != "current" || got.Servers[1].Health != "server_unavailable" {
		t.Fatalf("historical repo signals changed current/failed server health=%+v", got.Servers)
	}

	vm.Connected = false
	got = projectViewModel(vm, journal.Texts{})
	if got.Projection.State != "daemon_offline" || got.ReservationStatus.State != "daemon_offline" {
		t.Fatalf("offline projection=%+v reservations=%+v", got.Projection, got.ReservationStatus)
	}
	for _, server := range got.Servers {
		if server.Health != "daemon_offline" {
			t.Fatalf("offline server health=%+v", got.Servers)
		}
	}
}

func TestProjectViewModelBuildsSharedJournalWithTranslatedAndExactTime(t *testing.T) {
	now := time.Date(2026, 8, 23, 14, 0, 0, 0, time.Local)
	vm := guiapp.ViewModel{
		Repos: []guiapp.RepoViewModel{{ID: "docs", DisplayName: "Dokumenty"}},
		Activity: []guiapp.ActivityViewModel{{
			RepoID: "docs", Path: "plan.dwg", Kind: "modified", Stage: "published",
			Revision: 8, UpdatedAt: now.Add(-4 * time.Minute).Format(time.RFC3339),
		}},
	}
	got := projectViewModelAt(vm, now, journal.Texts{})
	if len(got.Journal) != 1 {
		t.Fatalf("journal=%#v", got.Journal)
	}
	entry := got.Journal[0]
	// The host gives the clock, not "4 minutes ago": the renderer recomputes
	// every journal timestamp with Intl and owns relative time in its language.
	if entry.RelativeTime != "13:56" || entry.ExactTime == "" || entry.Repository != "Dokumenty" || !strings.Contains(entry.Summary, "plan.dwg") {
		t.Fatalf("journal entry=%#v", entry)
	}
}

func TestProjectViewModelCarriesDaemonCycleAndPendingAction(t *testing.T) {
	started := time.Date(2026, 8, 23, 14, 0, 0, 0, time.UTC)
	earlier := started.Add(20 * time.Second).Format(time.RFC3339Nano)
	later := started.Add(40 * time.Second).Format(time.RFC3339Nano)
	vm := guiapp.ViewModel{
		Repos: []guiapp.RepoViewModel{
			{ID: "docs", Cycle: contract.CycleStatus{ID: 7, Phase: contract.CycleWaiting, NextTickAt: later}},
			{ID: "drawings", Cycle: contract.CycleStatus{ID: 9, Phase: contract.CycleRunning}},
			{ID: "archive", Cycle: contract.CycleStatus{ID: 3, Phase: contract.CycleWaiting, NextTickAt: earlier}},
		},
		PendingActions: []guiapp.PendingAction{{ID: "lock:1", Kind: "lock", RepoID: "docs", Label: "Zakładanie blokady", Phase: guiapp.ActionAwaitingProjection, StartedAt: started}},
	}
	got := projectViewModelAt(vm, started, journal.Texts{})
	if got.NextCycleAt != earlier || !got.CycleRunning || got.Repositories[0].Cycle.ID != 7 {
		t.Fatalf("cycle projection = %#v", got)
	}
	if len(got.PendingActions) != 1 || got.PendingActions[0].Phase != guiapp.ActionAwaitingProjection || got.PendingActions[0].StartedAt == "" {
		t.Fatalf("pending action projection = %#v", got.PendingActions)
	}
}

func TestPendingActionForTracksOnlyMutationsThatNeedProjectionBarrier(t *testing.T) {
	vm := guiapp.ViewModel{Repos: []guiapp.RepoViewModel{{ID: "docs", ServerID: "spot", ReservationCount: 2}}, Servers: []guiapp.ServerViewModel{{ID: "spot", ReservationsKnown: true}}}
	tracked := pendingActionFor(vm, ActionRequest{Kind: string(tray.IntentLock), RepoID: "docs"}, 12)
	if tracked.ID != "lock:12" || tracked.RepoID != "docs" || tracked.ServerID != "spot" || tracked.Label == "" || tracked.ReservationDelta != 1 || tracked.BaselineReservations != 2 || !tracked.BaselineReservationsKnown {
		t.Fatalf("tracked action = %#v", tracked)
	}
	if got := pendingActionFor(vm, ActionRequest{Kind: string(tray.IntentOpenFolder), RepoID: "docs"}, 13); got.ID != "" {
		t.Fatalf("presentation-only action was tracked = %#v", got)
	}
}

type recordingEmitter struct {
	name string
	data Snapshot
}

func (emitter *recordingEmitter) Emit(name string, data ...any) bool {
	emitter.name = name
	emitter.data = data[0].(Snapshot)
	return false // Wails reports cancellation, not successful delivery.
}

func TestOnChangeStoresAndEmitsSameRevision(t *testing.T) {
	emitter := &recordingEmitter{}
	service := &GUIService{snapshot: Snapshot{}, emitter: emitter}
	service.onChange(guiapp.ViewModel{Icon: guiapp.IconDisconnected})

	got := service.Snapshot()
	if got.Revision != 1 || emitter.name != snapshotEvent || emitter.data.Revision != got.Revision {
		t.Fatalf("snapshot=%+v event=%q/%+v", got, emitter.name, emitter.data)
	}
}

func TestRealmBrandingIsProjectedByRealmAndRequestedOnlyOnce(t *testing.T) {
	service := &GUIService{
		branding:            brandingClientStub{},
		brandingByRealm:     make(map[string]string),
		brandingRequested:   make(map[string]bool),
		brandingKeyByServer: make(map[string]string),
	}
	vm := guiapp.ViewModel{
		Connected: true,
		Servers: []guiapp.ServerViewModel{{
			ID: "cloud", RealmID: "realm-atmprojekt", DisplayName: "cloud.atmprojekt.pl",
		}},
	}
	first := projectViewModel(vm, journal.Texts{})
	requests := service.applyRealmBrandingLocked(vm, &first)
	if len(requests) != 1 || requests[0].serverID != "cloud" || first.Servers[0].AccentColor != "" {
		t.Fatalf("first branding projection=%+v requests=%+v", first.Servers, requests)
	}
	service.brandingByRealm[requests[0].key] = "#2D5A3D"
	second := projectViewModel(vm, journal.Texts{})
	requests = service.applyRealmBrandingLocked(vm, &second)
	if len(requests) != 0 || second.Servers[0].AccentColor != "#2D5A3D" {
		t.Fatalf("cached branding projection=%+v requests=%+v", second.Servers, requests)
	}

	// The same server ID joined to another realm must not inherit the previous
	// realm's colour while the new authoritative value is being requested.
	vm.Servers[0].RealmID = "realm-other"
	third := projectViewModel(vm, journal.Texts{})
	requests = service.applyRealmBrandingLocked(vm, &third)
	if len(requests) != 1 || third.Servers[0].AccentColor != "" {
		t.Fatalf("changed realm inherited stale branding: %+v requests=%+v", third.Servers, requests)
	}
}

func TestTriggerTranslatesOnlyEligibleClosedSetActions(t *testing.T) {
	actions := make(chan tray.Intent, 1)
	service := &GUIService{
		actions: actions,
		view: guiapp.ViewModel{
			Connected: true,
			Capabilities: map[string]bool{
				contract.CapRepoLock:               true,
				contract.CapRepoReservationList:    true,
				contract.CapRepoReservationRelease: true,
				contract.CapRepoPublish:            true,
				contract.CapNoticeAck:              true,
				contract.CapSystemRestart:          true,
				contract.CapSystemShutdown:         true,
			},
			Servers: []guiapp.ServerViewModel{{ID: "server-1", RealmID: "realm-1", RealmAlias: "acme"}},
			Repos: []guiapp.RepoViewModel{{
				ID: "repo-1", ServerID: "server-1", Attached: true,
				Access: contract.AccessReadWrite, LocalPath: `E:\Projekt`,
			}},
			Reservations: []guiapp.Reservation{{
				ID: "opaque-row", ServerID: "server-1", RepoID: "repo-1",
				Path: "plan.dwg", Token: "secret-fencing-token", CanRelease: true,
			}},
			Notices: []guiapp.NoticeViewModel{{ID: "notice-1", RepoID: "repo-1", Title: "Wydanie r8"}},
		},
	}

	accepted := service.Trigger(ActionRequest{Kind: string(tray.IntentActivate)})
	if !accepted.Accepted {
		t.Fatalf("activation rejected: %+v", accepted)
	}
	if intent := <-actions; intent.Kind != tray.IntentActivate {
		t.Fatalf("activation intent = %+v", intent)
	}
	accepted = service.Trigger(ActionRequest{Kind: string(tray.IntentLock), RepoID: "repo-1"})
	if !accepted.Accepted {
		t.Fatalf("lock rejected: %+v", accepted)
	}
	if intent := <-actions; intent.Kind != tray.IntentLock || intent.RepoID != "repo-1" {
		t.Fatalf("intent = %+v", intent)
	}
	accepted = service.Trigger(ActionRequest{Kind: string(tray.IntentPublish), RepoID: "repo-1"})
	if !accepted.Accepted {
		t.Fatalf("publish rejected: %+v", accepted)
	}
	if intent := <-actions; intent.Kind != tray.IntentPublish || intent.RepoID != "repo-1" {
		t.Fatalf("publish intent = %+v", intent)
	}
	accepted = service.Trigger(ActionRequest{Kind: string(tray.IntentAckNotice), NoticeID: "notice-1"})
	if !accepted.Accepted {
		t.Fatalf("notice ack rejected: %+v", accepted)
	}
	if intent := <-actions; intent.Kind != tray.IntentAckNotice || intent.NoticeID != "notice-1" {
		t.Fatalf("notice intent = %+v", intent)
	}
	service.view.Notices[0].Acked = true
	accepted = service.Trigger(ActionRequest{Kind: string(tray.IntentAckNotice), NoticeID: "notice-1"})
	if accepted.Accepted {
		t.Fatalf("acknowledged notice accepted again: %+v", accepted)
	}
	accepted = service.Trigger(ActionRequest{Kind: string(tray.IntentReleaseReservation), ReservationID: "opaque-row"})
	if !accepted.Accepted {
		t.Fatalf("reservation release rejected: %+v", accepted)
	}
	if intent := <-actions; intent.Kind != tray.IntentReleaseReservation || intent.ReservationID != "opaque-row" {
		t.Fatalf("reservation intent = %+v", intent)
	}
	accepted = service.Trigger(ActionRequest{Kind: string(tray.IntentSettings), ServerID: "server-1"})
	if !accepted.Accepted {
		t.Fatalf("settings rejected: %+v", accepted)
	}
	if intent := <-actions; intent.Kind != tray.IntentSettings || intent.ServerID != "server-1" {
		t.Fatalf("settings intent = %+v", intent)
	}
	accepted = service.Trigger(ActionRequest{Kind: string(tray.IntentSettings), ServerID: "server-1", RepoID: "repo-1"})
	if !accepted.Accepted {
		t.Fatalf("repository settings rejected: %+v", accepted)
	}
	if intent := <-actions; intent.Kind != tray.IntentSettings || intent.ServerID != "server-1" || intent.RepoID != "repo-1" {
		t.Fatalf("repository settings intent = %+v", intent)
	}
	accepted = service.Trigger(ActionRequest{Kind: string(tray.IntentRestartFileES)})
	if !accepted.Accepted {
		t.Fatalf("restart rejected: %+v", accepted)
	}
	if intent := <-actions; intent.Kind != tray.IntentRestartFileES {
		t.Fatalf("restart intent = %+v", intent)
	}
	accepted = service.Trigger(ActionRequest{Kind: string(tray.IntentShutdownFileES)})
	if !accepted.Accepted {
		t.Fatalf("shutdown rejected: %+v", accepted)
	}
	if intent := <-actions; intent.Kind != tray.IntentShutdownFileES {
		t.Fatalf("shutdown intent = %+v", intent)
	}
	if result := service.Trigger(ActionRequest{Kind: "delete_repository", RepoID: "repo-1"}); result.Accepted || result.Code != "action_unavailable" {
		t.Fatalf("unexpected action accepted: %+v", result)
	}
}

func TestTriggerRejectsLifecycleWithoutFreshCapability(t *testing.T) {
	actions := make(chan tray.Intent, 1)
	service := &GUIService{
		actions: actions,
		view: guiapp.ViewModel{
			Connected:    true,
			Stale:        true,
			Capabilities: map[string]bool{contract.CapSystemShutdown: true},
		},
	}
	if result := service.Trigger(ActionRequest{Kind: string(tray.IntentShutdownFileES)}); result.Accepted || result.Code != "action_unavailable" {
		t.Fatalf("stale shutdown accepted: %+v", result)
	}
	service.view.Stale = false
	service.view.Capabilities = map[string]bool{}
	if result := service.Trigger(ActionRequest{Kind: string(tray.IntentShutdownFileES)}); result.Accepted || result.Code != "action_unavailable" {
		t.Fatalf("uncapable shutdown accepted: %+v", result)
	}
}

func TestReservationProjectionNeverExposesFencingToken(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true,
		Capabilities: map[string]bool{
			contract.CapRepoReservationList: true, contract.CapRepoReservationRelease: true,
		},
		Servers: []guiapp.ServerViewModel{{ID: "server-1"}},
		Repos:   []guiapp.RepoViewModel{{ID: "repo-1", ServerID: "server-1", DisplayName: "Rysunki"}},
		Reservations: []guiapp.Reservation{{
			ID: "safe-row-id", ServerID: "server-1", RepoID: "repo-1", Path: "plan.dwg",
			Token: "never-send-this-token", OwnerLabel: "acme", CanRelease: true,
		}},
	}
	snapshot := projectViewModel(vm, journal.Texts{})
	if len(snapshot.Reservations) != 1 || snapshot.Reservations[0].ID != "safe-row-id" || !snapshot.Reservations[0].CanRelease {
		t.Fatalf("reservation projection = %+v", snapshot.Reservations)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "never-send-this-token") || strings.Contains(string(encoded), "token") {
		t.Fatalf("fencing token leaked into renderer JSON: %s", encoded)
	}
}

func TestServerCapacityReachesMainWindowWithoutChangingRights(t *testing.T) {
	capacity := &contract.StorageCapacityStatus{State: "stale", TotalBytes: 1000, AvailableBytes: 200}
	vm := guiapp.ViewModel{Connected: true, Servers: []guiapp.ServerViewModel{{ID: "spot", ClientRole: contract.ClientRoleReadOnly, StorageCapacity: capacity}}}
	snapshot := projectViewModel(vm, journal.Texts{})
	if len(snapshot.Servers) != 1 || snapshot.Servers[0].StorageCapacity != capacity || snapshot.Servers[0].ClientRole != contract.ClientRoleReadOnly {
		t.Fatal(snapshot.Servers)
	}
}

func TestLockReleaseProjectionLinksForeignReservationWithoutExposingToken(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true,
		Capabilities: map[string]bool{
			contract.CapLockReleaseRequest: true, contract.CapLockReleaseDismiss: true, contract.CapLockReleaseAccept: true,
		},
		Repos:        []guiapp.RepoViewModel{{ID: "docs", ServerID: "spot", DisplayName: "Rysunki"}},
		Reservations: []guiapp.Reservation{{ID: "safe-row", ServerID: "spot", RepoID: "docs", Path: "plans/a.dwg", Token: "opaque-token", CanRelease: false}},
		LockReleaseRequests: []guiapp.LockReleaseRequest{{
			ID: "request-1", ServerID: "spot", RepoID: "docs", Path: "plans/a.dwg", ObservedLockID: "opaque-token",
			Role: "requester", CounterpartyRealmAlias: "studio", State: "pending",
		}},
	}
	snapshot := projectViewModel(vm, journal.Texts{})
	if len(snapshot.Reservations) != 1 || snapshot.Reservations[0].LockReleaseRequestID != "request-1" || snapshot.Reservations[0].LockReleaseState != "pending" || snapshot.Reservations[0].CanRequestRelease {
		t.Fatalf("reservation request projection=%+v", snapshot.Reservations)
	}
	if len(snapshot.LockReleaseRequests) != 1 || snapshot.LockReleaseRequests[0].Repository != "Rysunki" {
		t.Fatalf("request projection=%+v", snapshot.LockReleaseRequests)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "opaque-token") || strings.Contains(string(encoded), "ObservedLockID") {
		t.Fatalf("fencing token escaped into Wails JSON: %s", encoded)
	}
}

func TestTranslateLockReleaseActionsRevalidatesRoleAndFence(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true,
		Capabilities: map[string]bool{
			contract.CapLockReleaseRequest: true, contract.CapLockReleaseDismiss: true, contract.CapLockReleaseAccept: true,
		},
		Reservations:        []guiapp.Reservation{{ID: "safe-row", ServerID: "spot", RepoID: "docs", Path: "a.dwg", Token: "token"}},
		LockReleaseRequests: []guiapp.LockReleaseRequest{{ID: "holder-request", ServerID: "spot", RepoID: "docs", Path: "b.dwg", Role: "holder", State: "pending"}},
	}
	intent, ok := translateAction(vm, ActionRequest{Kind: string(tray.IntentRequestLockRelease), ReservationID: "safe-row"})
	if !ok || intent.Kind != tray.IntentRequestLockRelease || intent.ReservationID != "safe-row" {
		t.Fatalf("request intent=%+v ok=%v", intent, ok)
	}
	intent, ok = translateAction(vm, ActionRequest{Kind: string(tray.IntentAcceptLockRelease), LockReleaseRequestID: "holder-request"})
	if !ok || intent.Kind != tray.IntentAcceptLockRelease || intent.LockReleaseRequestID != "holder-request" {
		t.Fatalf("accept intent=%+v ok=%v", intent, ok)
	}
	vm.LockReleaseRequests[0].Role = "requester"
	if _, ok := translateAction(vm, ActionRequest{Kind: string(tray.IntentDismissLockRelease), LockReleaseRequestID: "holder-request"}); ok {
		t.Fatal("requester projection was allowed to answer holder request")
	}
}

// "Utwórz kotwicę w Eksploratorze" is offered only where the daemon can make
// anchors (helper present) and only for a repository without a copy here.
func TestAnchorIsOfferedOnlyWhereTheDaemonCanMakeIt(t *testing.T) {
	vm := guiapp.ViewModel{
		Connected: true, Capabilities: map[string]bool{contract.CapRepoAttachIntent: true, contract.CapRepoAttachApprove: true},
		Servers: []guiapp.ServerViewModel{{ID: "office"}},
		Repos:   []guiapp.RepoViewModel{{ID: "oppo", ServerID: "office", DisplayName: "Oppo", State: contract.StateUnattached}},
	}
	if projectViewModel(vm, journal.Texts{}).Repositories[0].CanCreateAnchor {
		t.Fatal("anchor offered without the helper")
	}
	if _, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentCreateAnchor), RepoID: "oppo"}); allowed {
		t.Fatal("anchor intent accepted without the helper")
	}
	vm.Capabilities[contract.CapRepoExplorerAnchor] = true
	vm.VirtualFolders = &contract.VirtualFoldersStatus{}
	if projectViewModel(vm, journal.Texts{}).Repositories[0].CanCreateAnchor {
		t.Fatal("point offered while virtual folders are disabled")
	}
	if _, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentCreateAnchor), RepoID: "oppo"}); allowed {
		t.Fatal("point intent accepted while disabled")
	}
	vm.VirtualFolders.Servers = map[string]bool{"office": true}
	if !projectViewModel(vm, journal.Texts{}).Repositories[0].CanCreateAnchor {
		t.Fatal("anchor not offered with the helper")
	}
	intent, allowed := translateAction(vm, ActionRequest{Kind: string(tray.IntentCreateAnchor), RepoID: "oppo"})
	if !allowed || intent.Kind != tray.IntentCreateAnchor || intent.ServerID != "office" {
		t.Fatalf("intent=%+v allowed=%v", intent, allowed)
	}
	vm.Repos[0].Attached, vm.Repos[0].State = true, contract.StateActive
	if projectViewModel(vm, journal.Texts{}).Repositories[0].CanCreateAnchor {
		t.Fatal("anchor offered for a repository that already has a copy")
	}
}
