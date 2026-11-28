//go:build !windows

package activation

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"filees/internal/svnurl"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filees/pkg/clientview"
	"filees/pkg/onboarding"
	"filees/pkg/realmbranding"
	"filees/pkg/repoworker"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

func TestActivationStagesProofAndPublishesOneServiceRevision(t *testing.T) {
	manager, config := newActivationTestManager(t)
	grant := testActivationGrant(t, time.Now().Add(time.Hour))
	if err := manager.Stage(grant); err != nil {
		t.Fatal(err)
	}
	keys, _ := os.ReadFile(config.AuthorizedKeysFile)
	if !strings.Contains(string(keys), `restrict,command="`+config.ClientEntryPath+" "+grant.OperationID+" "+grant.ClientID+`"`) || !strings.Contains(string(keys), "ssh-ed25519") {
		t.Fatalf("staged authorized_keys=%s", keys)
	}
	if _, err := manager.Publish(context.Background(), grant); err == nil {
		t.Fatal("activation published without server proof receipt")
	}
	if err := manager.RecordProof(grant.OperationID, grant.ClientID); err != nil {
		t.Fatal(err)
	}
	revision, err := manager.Publish(context.Background(), grant)
	if err != nil || revision <= 1 {
		t.Fatalf("revision=%d err=%v", revision, err)
	}
	view, err := clientview.Load(filepath.Join(config.ServiceWorkingCopy, "clients", grant.ClientID, "view.json"))
	if err != nil || !view.CanCreateRepositories() || view.Capabilities == nil || view.ServerDisplayName != config.ServerDisplayName {
		t.Fatalf("activation view capabilities=%+v err=%v", view.Capabilities, err)
	}
	again, err := manager.Publish(context.Background(), grant)
	if err != nil || again != revision {
		t.Fatalf("idempotent publish=%d err=%v, want %d", again, err, revision)
	}
	realmPath := filepath.Join(config.ServiceWorkingCopy, "admin", "realms", grant.RealmID+".json")
	var realm Realm
	if err := readStrict(realmPath, RealmSchema, &realm); err != nil {
		t.Fatal(err)
	}
	realm.Alias = "acme"
	if err := atomicWriteJSON(realmPath, realm, 0o600); err != nil {
		t.Fatal(err)
	}
	commitServiceFixture(t, config.SVNBinary, "fixture: realm alias claimed", realmPath)
	second := testActivationGrant(t, time.Now().Add(time.Hour))
	second.RealmID = grant.RealmID
	if err := manager.Stage(second); err != nil {
		t.Fatal(err)
	}
	if err := manager.RecordProof(second.OperationID, second.ClientID); err != nil {
		t.Fatal(err)
	}
	secondRevision, err := manager.Publish(context.Background(), second)
	if err != nil || secondRevision <= revision {
		t.Fatalf("second client in realm revision=%d err=%v, first=%d", secondRevision, err, revision)
	}
	secondView, err := clientview.Load(filepath.Join(config.ServiceWorkingCopy, "clients", second.ClientID, "view.json"))
	if err != nil || secondView.RealmAlias != "acme" {
		t.Fatalf("joined client realm alias=%q err=%v, want acme", secondView.RealmAlias, err)
	}
	if err := manager.RecordProof(grant.OperationID, grant.ClientID); err != nil {
		t.Fatalf("active client was denied subsequent SVN entry: %v", err)
	}
	revokeRevision, err := manager.Revoke(context.Background(), grant.ClientID, "administrator requested redeploy")
	if err != nil || revokeRevision <= revision {
		t.Fatalf("revoke revision=%d err=%v", revokeRevision, err)
	}
	if again, err := manager.Revoke(context.Background(), grant.ClientID, "administrator requested redeploy"); err != nil || again != revokeRevision {
		t.Fatalf("idempotent revoke revision=%d err=%v", again, err)
	}
	if _, err := manager.Revoke(context.Background(), grant.ClientID, "different reason"); err == nil {
		t.Fatal("conflicting revoke reason was accepted")
	}
	if err := manager.RecordProof(grant.OperationID, grant.ClientID); err == nil {
		t.Fatal("revoked key retained SVN entry")
	}
	keys, _ = os.ReadFile(config.AuthorizedKeysFile)
	if strings.Contains(string(keys), grant.ClientID) {
		t.Fatalf("revoked client remains in authorized_keys: %s", keys)
	}
	for _, path := range []string{
		filepath.Join(config.ServiceWorkingCopy, "admin", "clients", grant.ClientID+".json"),
		filepath.Join(config.ServiceWorkingCopy, "clients", grant.ClientID, "view.json"),
		filepath.Join(config.ServiceWorkingCopy, "admin", "audit", grant.OperationID+".json"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("published path %s: %v", path, err)
		}
	}
	authz, _ := os.ReadFile(config.AuthzFile)
	if strings.Contains(string(authz), "[/clients/"+grant.ClientID+"]") || !strings.Contains(string(authz), "[/clients/"+second.ClientID+"]") {
		t.Fatalf("revoked/active authz=%s", authz)
	}
}

func TestGalleryAnnouncementOnlyForSelectedDesktopRealm(t *testing.T) {
	m, cfg := newActivationTestManager(t)
	first := testActivationGrant(t, time.Now().Add(time.Hour))
	m.config.GalleryReaderRealm = first.RealmID
	for i := 0; i < 2; i++ {
		g := first
		if i == 1 {
			g = testActivationGrant(t, time.Now().Add(time.Hour))
		}
		if err := m.Stage(g); err != nil {
			t.Fatal(err)
		}
		if err := m.RecordProof(g.OperationID, g.ClientID); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Publish(t.Context(), g); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(t.TempDir(), "projection")
		runActivationCommand(t, cfg.SVNBinary, "checkout", svnurl.File(cfg.ServiceRepository)+"/clients/"+g.ClientID, dest)
		state, _, index := clientview.ObserveGallery(dest)
		if (i == 0 && state != "supported") || (i == 1 && state != "unsupported") || len(index) != 0 {
			t.Fatal(i, state, index)
		}
	}
}

func TestParseSVNRevisionOutputWithSandboxNotice(t *testing.T) {
	for _, output := range []string{
		"58\n",
		"[SECURITY] pledge reduced promises=\"stdio rpath\"\n58\n",
		"58\n[SECURITY] pledge reduced promises=\"stdio rpath\"\n",
	} {
		if got, err := parseSVNRevisionOutput([]byte(output)); err != nil || got != 58 {
			t.Fatalf("output %q: revision=%d err=%v", output, got, err)
		}
	}
	for _, output := range []string{"", "[SECURITY] pledge\n", "58\n59\n", "0\n"} {
		if got, err := parseSVNRevisionOutput([]byte(output)); err == nil || got != 0 {
			t.Fatalf("accepted invalid revision %q: %d, %v", output, got, err)
		}
	}
}

type interruptedRevokeRunner struct{ failNextInfo bool }

func (r *interruptedRevokeRunner) Output(ctx context.Context, command string, args ...string) ([]byte, error) {
	output, err := (ExecRunner{}).Output(ctx, command, args...)
	if err != nil {
		return output, err
	}
	if len(args) > 0 && args[0] == "info" {
		if r.failNextInfo {
			r.failNextInfo = false
			return []byte("[SECURITY] interrupted revision query\n"), nil
		}
		return append([]byte("[SECURITY] pledge reduced promises\n"), output...), nil
	}
	return output, nil
}

func TestRevokeResumesAfterPublicCommitAndRevisionQueryFailure(t *testing.T) {
	manager, config := newActivationTestManager(t)
	grant := testActivationGrant(t, time.Now().Add(time.Hour))
	if err := manager.Stage(grant); err != nil {
		t.Fatal(err)
	}
	if err := manager.RecordProof(grant.OperationID, grant.ClientID); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Publish(context.Background(), grant); err != nil {
		t.Fatal(err)
	}
	runner := &interruptedRevokeRunner{failNextInfo: true}
	manager.runner = runner
	const reason = "administrator requested revoke"
	if _, err := manager.Revoke(context.Background(), grant.ClientID, reason); err == nil {
		t.Fatal("revision query failure was reported as success")
	}
	interrupted, err := readRecord(manager.recordPath(grant.OperationID))
	if err != nil || interrupted.State != "revoking" {
		t.Fatalf("canonical state after interrupted revoke: %+v, %v", interrupted, err)
	}
	revision, err := manager.Revoke(context.Background(), grant.ClientID, reason)
	if err != nil || revision <= 0 {
		t.Fatalf("resumed revoke: revision=%d err=%v", revision, err)
	}
	completed, err := readRecord(manager.recordPath(grant.OperationID))
	if err != nil || completed.State != "revoked" || completed.ServiceRevision != revision {
		t.Fatalf("canonical state after recovery: %+v, %v", completed, err)
	}
	if _, err := os.Stat(filepath.Join(config.ServiceWorkingCopy, "admin", "audit", grant.OperationID+"-revoke.json")); err != nil {
		t.Fatalf("revoke audit absent: %v", err)
	}
}

func TestReconcileServerDisplayNameCutsLegacyViewsOverInOnePass(t *testing.T) {
	manager, config := newActivationTestManager(t)
	grants := []onboarding.ActivationGrant{
		testActivationGrant(t, time.Now().Add(time.Hour)),
		testActivationGrant(t, time.Now().Add(time.Hour)),
	}
	viewPaths := make([]string, 0, len(grants))
	expectedGenerations := make(map[string]int64, len(grants))
	for _, grant := range grants {
		if err := manager.Stage(grant); err != nil {
			t.Fatal(err)
		}
		if err := manager.RecordProof(grant.OperationID, grant.ClientID); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Publish(context.Background(), grant); err != nil {
			t.Fatal(err)
		}
		viewPath := filepath.Join(config.ServiceWorkingCopy, "clients", grant.ClientID, "view.json")
		raw, err := os.ReadFile(viewPath)
		if err != nil {
			t.Fatal(err)
		}
		var legacy map[string]any
		if err := json.Unmarshal(raw, &legacy); err != nil {
			t.Fatal(err)
		}
		legacy["schema"] = "filees.client-view/v1"
		delete(legacy, "server_display_name")
		raw, err = json.MarshalIndent(legacy, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(viewPath, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		viewPaths = append(viewPaths, viewPath)
		expectedGenerations[viewPath] = int64(legacy["generation"].(float64)) + 1
	}
	commit := []string{"commit", "--non-interactive", "--no-auth-cache", "-m", "legacy fixture"}
	runActivationCommand(t, config.SVNBinary, append(commit, viewPaths...)...)

	manager.config.ServerDisplayName = "Cloud ATM Projekt"
	updated, err := manager.ReconcileServerDisplayName(context.Background())
	if err != nil || updated != 2 {
		t.Fatalf("updated=%d err=%v", updated, err)
	}
	var committedRevision string
	for _, viewPath := range viewPaths {
		view, err := clientview.Load(viewPath)
		if err != nil || view.Schema != clientview.Schema || view.ServerDisplayName != "Cloud ATM Projekt" || view.Generation != expectedGenerations[viewPath] {
			t.Fatalf("reconciled view=%+v err=%v", view, err)
		}
		output, err := exec.Command(config.SVNBinary, "info", "--show-item", "last-changed-revision", viewPath).CombinedOutput()
		if err != nil {
			t.Fatalf("svn info: %v: %s", err, output)
		}
		revision := strings.TrimSpace(string(output))
		if committedRevision != "" && revision != committedRevision {
			t.Fatalf("views were not published atomically: revisions %s and %s", committedRevision, revision)
		}
		committedRevision = revision
	}
	if updated, err := manager.ReconcileServerDisplayName(context.Background()); err != nil || updated != 0 {
		t.Fatalf("idempotent updated=%d err=%v", updated, err)
	}
}

func TestEnsureRealmAcceptsExistingPublicBranding(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "realm.json")
	wanted := Realm{Schema: RealmSchema, RealmID: uuid.NewString(), State: "active", CreatedAt: time.Now().UTC()}
	if _, err := ensureRealm(path, wanted); err != nil {
		t.Fatal(err)
	}
	branded := wanted
	branded.PublicBranding = &realmbranding.Branding{LeadingColor: realmbranding.DefaultLeadingColor}
	if err := atomicWriteJSON(path, branded, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ensureRealm(path, wanted)
	if err != nil {
		t.Fatal(err)
	}
	if got.PublicBranding == nil || got.PublicBranding.LeadingColor != realmbranding.DefaultLeadingColor {
		t.Fatalf("ensureRealm dropped public_branding: %+v", got.PublicBranding)
	}
}

func TestPublishJoinsRealmWithPublicBranding(t *testing.T) {
	manager, config := newActivationTestManager(t)
	first := testActivationGrant(t, time.Now().Add(time.Hour))
	if err := manager.Stage(first); err != nil {
		t.Fatal(err)
	}
	if err := manager.RecordProof(first.OperationID, first.ClientID); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Publish(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	publisher := repoworker.ServicePublisher{
		ServiceWC:     config.ServiceWorkingCopy,
		DataAuthzFile: config.DataAuthzFile,
		Runner:        repoworker.SVNPublishRunner{SVN: config.SVNBinary, WorkingCopy: config.ServiceWorkingCopy},
	}
	if _, err := publisher.SetRealmPublicBranding(context.Background(), first.RealmID, realmbranding.Default()); err != nil {
		t.Fatal(err)
	}
	second := testActivationGrant(t, time.Now().Add(time.Hour))
	second.RealmID = first.RealmID
	if err := manager.Stage(second); err != nil {
		t.Fatal(err)
	}
	if err := manager.RecordProof(second.OperationID, second.ClientID); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Publish(context.Background(), second); err != nil {
		t.Fatalf("publish into branded realm: %v", err)
	}
	var realm Realm
	if err := readStrict(filepath.Join(config.ServiceWorkingCopy, "admin", "realms", first.RealmID+".json"), RealmSchema, &realm); err != nil {
		t.Fatal(err)
	}
	if realm.PublicBranding == nil || realm.PublicBranding.LeadingColor != realmbranding.DefaultLeadingColor {
		t.Fatalf("join stripped public_branding: %+v", realm.PublicBranding)
	}
}

func TestLaterActivationInheritsCanonicalRealmGrant(t *testing.T) {
	manager, config := newActivationTestManager(t)
	activate := func(realmID string) onboarding.ActivationGrant {
		grant := testActivationGrant(t, time.Now().Add(time.Hour))
		grant.RealmID = realmID
		if err := manager.Stage(grant); err != nil {
			t.Fatal(err)
		}
		if err := manager.RecordProof(grant.OperationID, grant.ClientID); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Publish(context.Background(), grant); err != nil {
			t.Fatal(err)
		}
		return grant
	}
	ownerRealm, recipientRealm := uuid.NewString(), uuid.NewString()
	activate(ownerRealm)
	firstRecipient := activate(recipientRealm)
	repoID := uuid.NewString()
	url := "svn+ssh://_filees-client@example/repos/" + repoID
	publisher := repoworker.ServicePublisher{ServiceWC: config.ServiceWorkingCopy, DataAuthzFile: config.DataAuthzFile, Runner: repoworker.SVNPublishRunner{SVN: config.SVNBinary, WorkingCopy: config.ServiceWorkingCopy}}
	if err := publisher.Publish(context.Background(), repoID, ownerRealm, "Shared", url, ""); err != nil {
		t.Fatal(err)
	}
	if err := publisher.Activate(context.Background(), repoID, ownerRealm); err != nil {
		t.Fatal(err)
	}
	if _, err := publisher.Grant(context.Background(), ownerRealm, recipientRealm, repoID, "r"); err != nil {
		t.Fatal(err)
	}
	firstView, _ := clientview.Load(filepath.Join(config.ServiceWorkingCopy, "clients", firstRecipient.ClientID, "view.json"))
	if len(firstView.Repositories) != 1 {
		t.Fatalf("first recipient view=%+v", firstView.Repositories)
	}
	secondRecipient := activate(recipientRealm)
	secondView, err := clientview.Load(filepath.Join(config.ServiceWorkingCopy, "clients", secondRecipient.ClientID, "view.json"))
	if err != nil || len(secondView.Repositories) != 1 || secondView.Repositories[0].RepoID != repoID || secondView.Repositories[0].Access != "r" {
		t.Fatalf("second recipient view=%+v err=%v", secondView.Repositories, err)
	}
	authz, _ := os.ReadFile(config.DataAuthzFile)
	if !strings.Contains(string(authz), firstRecipient.ClientID) || !strings.Contains(string(authz), secondRecipient.ClientID) {
		t.Fatalf("data authz=%s", authz)
	}
}

// TestRevokeRealmRevokesEveryClientOfThatRealmOnly is the whole-realm-revoke
// regression guard (AUTOLOCK_CREATOR_OWNERSHIP_CONCEPT_V2.md §5 "Poziom 3"):
// two active clients and one staged proof-session client sharing one realm are
// all revoked in a single call, while an active client of a different realm is
// left untouched.
func TestRevokeRealmRevokesEveryClientOfThatRealmOnly(t *testing.T) {
	manager, config := newActivationTestManager(t)
	realmID := uuid.NewString()

	activate := func(realm string) onboarding.ActivationGrant {
		grant := testActivationGrant(t, time.Now().Add(time.Hour))
		grant.RealmID = realm
		if err := manager.Stage(grant); err != nil {
			t.Fatal(err)
		}
		if err := manager.RecordProof(grant.OperationID, grant.ClientID); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Publish(context.Background(), grant); err != nil {
			t.Fatal(err)
		}
		return grant
	}
	a := activate(realmID)
	b := activate(realmID)
	staged := testActivationGrant(t, time.Now().Add(time.Hour))
	staged.RealmID = realmID
	if err := manager.Stage(staged); err != nil {
		t.Fatal(err)
	}
	lease, err := manager.ClaimSession(staged.OperationID, staged.ClientID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	other := activate(uuid.NewString())

	revoked, err := manager.RevokeRealm(context.Background(), realmID, "left the team")
	if err != nil {
		t.Fatal(err)
	}
	if len(revoked) != 3 || !containsClient(revoked, a.ClientID) || !containsClient(revoked, b.ClientID) || !containsClient(revoked, staged.ClientID) {
		t.Fatalf("revoked=%v, want exactly [%s %s %s]", revoked, a.ClientID, b.ClientID, staged.ClientID)
	}
	leaseRevoked, err := lease.Revoked()
	if err != nil {
		t.Fatal(err)
	}
	if !leaseRevoked || manager.SessionAllowed(staged.OperationID, staged.ClientID) {
		t.Fatal("realm revoke left staged proof session live")
	}
	keys, _ := os.ReadFile(config.AuthorizedKeysFile)
	if strings.Contains(string(keys), a.ClientID) || strings.Contains(string(keys), b.ClientID) || strings.Contains(string(keys), staged.ClientID) {
		t.Fatalf("revoked realm's clients remain authorized: %s", keys)
	}
	if !strings.Contains(string(keys), other.ClientID) {
		t.Fatalf("other realm's client was wrongly deauthorized: %s", keys)
	}

	// Idempotent: a second call finds nothing left to revoke for this realm.
	if revoked, err := manager.RevokeRealm(context.Background(), realmID, "left the team"); err != nil || len(revoked) != 0 {
		t.Fatalf("second call revoked=%v err=%v, want none", revoked, err)
	}
}

func TestRealmRemovalFenceBlocksNewCredentialsAndRevokesExactSnapshot(t *testing.T) {
	manager, config := newActivationTestManager(t)
	realmID, operationID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC()
	manager.now = func() time.Time { return now }
	activate := func(realm string) onboarding.ActivationGrant {
		grant := testActivationGrant(t, now.Add(time.Hour))
		grant.RealmID = realm
		if err := manager.Stage(grant); err != nil {
			t.Fatal(err)
		}
		if err := manager.RecordProof(grant.OperationID, grant.ClientID); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Publish(context.Background(), grant); err != nil {
			t.Fatal(err)
		}
		return grant
	}
	a, b := activate(realmID), activate(realmID)
	other := activate(uuid.NewString())
	staged := testActivationGrant(t, now.Add(time.Minute))
	staged.RealmID = realmID
	if err := manager.Stage(staged); err != nil {
		t.Fatal(err)
	}
	lease, err := manager.ClaimSession(a.OperationID, a.ClientID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	snapshot := []string{b.ClientID, staged.ClientID, a.ClientID}
	if err := manager.FenceRealmRemoval(realmID, operationID, []string{a.ClientID}); err == nil {
		t.Fatal("incomplete credential snapshot was fenced")
	}
	bRecord, err := readRecord(manager.recordPath(b.OperationID))
	if err != nil {
		t.Fatal(err)
	}
	bRecord.State, bRecord.RevokeReason, bRecord.RevokedAt = "revoking", "independent revoke", &now
	if err := atomicWriteJSON(manager.recordPath(b.OperationID), bRecord, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.FenceRealmRemoval(realmID, operationID, snapshot); err == nil {
		t.Fatal("credential already revoking for another operation was fenced")
	}
	bRecord.State, bRecord.RevokeReason, bRecord.RevokedAt = "active", "", nil
	if err := atomicWriteJSON(manager.recordPath(b.OperationID), bRecord, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.FenceRealmRemoval(realmID, operationID, snapshot); err != nil {
		t.Fatal(err)
	}
	if err := manager.FenceRealmRemoval(realmID, operationID, snapshot); err != nil {
		t.Fatalf("idempotent fence: %v", err)
	}
	if err := manager.FenceRealmRemoval(realmID, uuid.NewString(), snapshot); err == nil {
		t.Fatal("different operation replaced realm removal fence")
	}
	reloaded, err := New(config, nil)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.now = func() time.Time { return now.Add(2 * time.Minute) }
	if persisted, found, err := reloaded.RealmRemovalFenceForRealm(realmID); err != nil || !found || persisted.OperationID != operationID || len(persisted.ClientIDs) != 3 || !idSet(persisted.ClientIDs)[a.ClientID] || !idSet(persisted.ClientIDs)[b.ClientID] || !idSet(persisted.ClientIDs)[staged.ClientID] {
		t.Fatalf("persisted fence=%+v found=%v err=%v", persisted, found, err)
	}
	if err := reloaded.Stage(a); err != nil {
		t.Fatalf("existing staged identity replay was blocked: %v", err)
	}
	late := testActivationGrant(t, now.Add(time.Hour))
	late.RealmID = realmID
	if err := reloaded.Stage(late); err == nil || !strings.Contains(err.Error(), "being removed") {
		t.Fatalf("late realm credential stage=%v", err)
	}
	foreignLate := testActivationGrant(t, now.Add(time.Hour))
	foreignLate.RealmID = other.RealmID
	if err := reloaded.Stage(foreignLate); err != nil {
		t.Fatalf("other realm was fenced: %v", err)
	}

	revoked, err := reloaded.RevokeRealmRemoval(context.Background(), realmID, operationID, snapshot, "realm removal confirmed")
	if err != nil || len(revoked) != 2 || !containsClient(revoked, a.ClientID) || !containsClient(revoked, b.ClientID) {
		t.Fatalf("revoked=%v err=%v", revoked, err)
	}
	if revoked, err := reloaded.RevokeRealmRemoval(context.Background(), realmID, operationID, snapshot, "realm removal confirmed"); err != nil || len(revoked) != 0 {
		t.Fatalf("idempotent exact revoke=%v err=%v", revoked, err)
	}
	if revoked, err := lease.Revoked(); err != nil || !revoked {
		t.Fatalf("live lease revoked=%v err=%v", revoked, err)
	}
	keys, err := os.ReadFile(config.AuthorizedKeysFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(keys), a.ClientID) || strings.Contains(string(keys), b.ClientID) || !strings.Contains(string(keys), other.ClientID) {
		t.Fatalf("realm removal authorized_keys=%s", keys)
	}
}

func containsClient(list []string, id string) bool {
	for _, v := range list {
		if v == id {
			return true
		}
	}
	return false
}

func TestExpiredStagingIsFailClosedAndRemovedFromRuntimeAccess(t *testing.T) {
	manager, config := newActivationTestManager(t)
	now := time.Now().UTC()
	manager.now = func() time.Time { return now }
	grant := testActivationGrant(t, now.Add(time.Minute))
	if err := manager.Stage(grant); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if err := manager.RecordProof(grant.OperationID, grant.ClientID); err == nil {
		t.Fatal("expired staged key produced a proof receipt")
	}
	count, err := manager.CleanupExpired()
	if err != nil || count != 1 {
		t.Fatalf("cleanup count=%d err=%v", count, err)
	}
	keys, _ := os.ReadFile(config.AuthorizedKeysFile)
	if strings.Contains(string(keys), grant.ClientID) {
		t.Fatalf("expired client remains authorized: %s", keys)
	}
}

// TestPublishSucceedsAfterTTLExpiryWhenAlreadyActive is the A-02 regression
// guard: Publish previously called HasProof (hard TTL-gated) before ever
// reading the record, so its own already-active short-circuit was
// unreachable once the grant's TTL had passed - a lost finish response
// followed by a retry past TTL could never recover the already-published
// revision. It must now be reachable regardless of TTL, but only for a
// grant that genuinely matches the persisted record.
func TestPublishSucceedsAfterTTLExpiryWhenAlreadyActive(t *testing.T) {
	manager, _ := newActivationTestManager(t)
	now := time.Now().UTC()
	manager.now = func() time.Time { return now }
	grant := testActivationGrant(t, now.Add(time.Hour))
	if err := manager.Stage(grant); err != nil {
		t.Fatal(err)
	}
	if err := manager.RecordProof(grant.OperationID, grant.ClientID); err != nil {
		t.Fatal(err)
	}
	revision, err := manager.Publish(context.Background(), grant)
	if err != nil {
		t.Fatal(err)
	}

	// Advance well past the grant's own TTL - a naive HasProof-first Publish
	// would now reject even a replay of the exact same, already-published
	// grant.
	now = now.Add(2 * time.Hour)
	replay, err := manager.Publish(context.Background(), grant)
	if err != nil {
		t.Fatalf("post-TTL replay of an already-active grant failed: %v", err)
	}
	if replay != revision {
		t.Fatalf("post-TTL replay revision=%d, want %d", replay, revision)
	}

	// A genuinely different grant for the same OperationID must still be
	// rejected post-TTL, not silently treated as "already active" just
	// because a record for that OperationID happens to exist.
	conflicting := grant
	conflicting.ClientID = uuid.NewString()
	if _, err := manager.Publish(context.Background(), conflicting); err == nil {
		t.Fatal("conflicting grant for the same operation was accepted post-TTL")
	}
}

func TestRenderAccessLockedBranchesOnKind(t *testing.T) {
	manager, config := newActivationTestManager(t)
	config.MobileEntryPath = "/usr/local/libexec/filees/filees-mobile-v1"
	manager, err := New(config, nil)
	if err != nil {
		t.Fatal(err)
	}

	desktop := testActivationGrant(t, time.Now().Add(time.Hour))
	if err := manager.Stage(desktop); err != nil {
		t.Fatal(err)
	}
	mobile := testActivationGrant(t, time.Now().Add(time.Hour))
	mobile.Kind = onboarding.KindMobile
	if err := manager.Stage(mobile); err != nil {
		t.Fatal(err)
	}

	keys, err := os.ReadFile(config.AuthorizedKeysFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(keys), `restrict,command="`+config.ClientEntryPath+" "+desktop.OperationID+" "+desktop.ClientID+`"`) {
		t.Fatalf("desktop (empty Kind) command line missing or wrong: %s", keys)
	}
	if !strings.Contains(string(keys), `restrict,command="`+config.MobileEntryPath+" "+mobile.OperationID+" "+mobile.ClientID+`"`) {
		t.Fatalf("mobile command line missing or wrong: %s", keys)
	}

	// Mobile records still get an authz stanza too (deliberate, see
	// implementation notes (not distributed) S3.1 - harmless and not
	// worth filtering).
	authz, err := os.ReadFile(config.AuthzFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(authz), mobile.ClientID+" = r") {
		t.Fatalf("mobile client missing from authz: %s", authz)
	}
}

func TestRenderAccessLockedRequiresMobileEntryPathConfigured(t *testing.T) {
	manager, _ := newActivationTestManager(t)
	grant := testActivationGrant(t, time.Now().Add(time.Hour))
	grant.Kind = onboarding.KindMobile
	if err := manager.Stage(grant); err == nil {
		t.Fatal("staged a mobile record with mobile_entry_path unconfigured")
	}
}

func TestSameGrantRejectsMismatchedKind(t *testing.T) {
	manager, config := newActivationTestManager(t)
	config.MobileEntryPath = "/usr/local/libexec/filees/filees-mobile-v1"
	manager, err := New(config, nil)
	if err != nil {
		t.Fatal(err)
	}
	grant := testActivationGrant(t, time.Now().Add(time.Hour))
	if err := manager.Stage(grant); err != nil {
		t.Fatal(err)
	}
	resumed := grant
	resumed.Kind = onboarding.KindMobile
	if err := manager.Stage(resumed); err == nil {
		t.Fatal("resume with a different Kind than the original stage was accepted")
	}
}

func newActivationTestManager(t *testing.T) (*Manager, Config) {
	t.Helper()
	svn, err := exec.LookPath("svn")
	if err != nil {
		t.Skip("svn unavailable")
	}
	svnadmin, err := exec.LookPath("svnadmin")
	if err != nil {
		t.Skip("svnadmin unavailable")
	}
	svnserve, err := exec.LookPath("svnserve")
	if err != nil {
		t.Skip("svnserve unavailable")
	}
	root := t.TempDir()
	repository, wc := filepath.Join(root, "repository"), filepath.Join(root, "wc")
	runActivationCommand(t, svnadmin, "create", repository)
	runActivationCommand(t, svn, "mkdir", "--non-interactive", "--no-auth-cache", "-m", "init proof", svnurl.File(repository)+"/proof")
	runActivationCommand(t, svn, "checkout", "--non-interactive", "--no-auth-cache", svnurl.File(repository), wc)
	config := Config{
		ServerDisplayName: "Serwer testowy",
		Root:              filepath.Join(root, "activation"), AuthorizedKeysFile: filepath.Join(root, "authorized_keys"),
		AuthzFile: filepath.Join(root, "authz"), DataAuthzFile: filepath.Join(root, "data.authz"), ServiceWorkingCopy: wc, ServiceRepository: repository,
		// The entry path is absolute on the platform running the test. It was
		// "/usr/local/libexec/...", which is where it really lives on the
		// OpenBSD server but is not absolute on Windows, so New() rejected a
		// config the test calls valid. Its content does not matter here: it is
		// only pasted into authorized_keys as the forced command.
		RepositoryName: "filees-service", ClientEntryPath: filepath.Join(root, "libexec", "filees-client-entry"),
		SVNBinary: svn, SVNServeBinary: svnserve,
	}
	manager, err := New(config, nil)
	if err != nil {
		t.Fatal(err)
	}
	return manager, config
}

func testActivationGrant(t *testing.T, expires time.Time) onboarding.ActivationGrant {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return onboarding.ActivationGrant{
		OperationID: uuid.NewString(), DeployRequestID: uuid.NewString(), ClientID: uuid.NewString(), RealmID: uuid.NewString(),
		InstallationPublicKey:   strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " filees:test",
		InstallationFingerprint: ssh.FingerprintSHA256(key), ExpiresAt: expires,
	}
}

// commitServiceFixture makes prepared data part of the repository, which is
// the only form the product recognises.
//
// Manager.Publish reconciles the service working copy before it does anything
// else — svn cleanup, revert -R, cleanup --remove-unversioned, update — so a
// file merely written into that working copy is discarded before any code can
// read it. That reconciliation is a production guarantee, not an obstacle: a
// service commit must carry repository state and nothing else. It is not to be
// weakened so that a fixture survives.
//
// In the product these records arrive through product operations that commit
// them: realm.alias_claim → ticket CLAIM_REALM_ALIAS → RealmAliases.Claim for
// an alias, and ServicePublisher.Publish for a canonical repository record.
// A fixture stands in for that by committing the prepared paths itself, and
// only those paths.
//
// Measured 2026-09-09 on Debian 13: without this, the realm file still carried
// alias="acme" after Stage and after RecordProof, and had lost it after
// Publish. On Windows the same fixtures survived, so three assertions here
// were being satisfied by accident and the behaviour they name — a joining
// client inheriting the realm alias, a mobile view inheriting repositories —
// had no working coverage at all.
func commitServiceFixture(t *testing.T, svn, message string, paths ...string) {
	t.Helper()
	targets := make([]string, 0, len(paths))
	for _, path := range paths {
		// A record being created must be added; one being changed is already
		// versioned and adding it again is an error, not a no-op.
		// Work out what to commit BEFORE adding anything. svn add makes a
		// directory locally known, so afterwards svn info answers for a path
		// that still does not exist in the repository, and the walk below
		// would stop one level too low.
		//
		// Commit the topmost path that had to be created, not the leaf: svn
		// refuses a commit whose parent directory is itself newly added and
		// absent from the change set. admin/repositories is exactly that case
		// the first time a canonical record appears.
		target := path
		for {
			parent := filepath.Dir(target)
			if parent == target {
				break
			}
			if err := exec.Command(svn, "info", "--non-interactive", parent).Run(); err == nil {
				break
			}
			target = parent
		}
		// A record being created must be added; one being changed is already
		// versioned and adding it again is an error, not a no-op.
		if err := exec.Command(svn, "info", "--non-interactive", path).Run(); err != nil {
			runActivationCommand(t, svn, "add", "--parents", "--non-interactive", path)
		}
		targets = append(targets, target)
	}
	args := append([]string{"commit", "--non-interactive", "--no-auth-cache", "-m", message}, targets...)
	runActivationCommand(t, svn, args...)
}

func runActivationCommand(t *testing.T, command string, args ...string) {
	t.Helper()
	if output, err := exec.Command(command, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v: %s", command, args, err, output)
	}
}
