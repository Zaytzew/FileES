//go:build !windows

package servertool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filees/internal/mobileworker"
	"filees/pkg/clientview"
	"filees/pkg/repoworker"
	"filees/pkg/serverconfig"
)

// enableDemoPhone turns the fixture's server into a demo server offering the
// phone demo, and answers a lock guard that accepts every commit: the production
// worker is not installed here.
func (f mobileWorkerFixture) enableDemoPhone(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	config["demo"] = map[string]any{"realm_ttl": "120m", "phone_realm_ttl": "168h"}
	config["repositories"].(map[string]any)["deletion_retention_days"] = 0
	if raw, err = json.Marshal(config); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	guard := filepath.Join(filepath.Dir(f.configPath), "guard.sh")
	script := "#!/bin/sh\nif [ \"$1\" = --lock-guard-version ]; then echo '" + repoworker.LockGuardVersion + "'; fi\nexit 0\n"
	if err := os.WriteFile(guard, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return guard
}

func TestDemoPhoneFinishSeedsARepositoryThatEndsWithTheRealm(t *testing.T) {
	f := newMobileWorkerFixture(t)
	guard := f.enableDemoPhone(t)
	operationID, clientID := f.stageMobileInstallation(t)
	var proofOut, proofErr bytes.Buffer
	if code := runMobileProofWorker(f.configPath, []string{operationID, clientID}, &proofOut, &proofErr); code != ExitOK {
		t.Fatalf("proof code=%d stderr=%s", code, proofErr.String())
	}
	var stdout, stderr bytes.Buffer
	if code := runMobileFinishWorkerWithGuard(f.configPath, guard, []string{operationID, clientID}, &stdout, &stderr); code != ExitOK {
		t.Fatalf("finish code=%d stderr=%s", code, stderr.String())
	}

	view, err := clientview.Load(filepath.Join(f.serviceWC, "clients", clientID, "view.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Repositories) != 1 {
		t.Fatalf("repositories=%+v, want the sample one", view.Repositories)
	}
	repository := view.Repositories[0]
	if repository.DisplayName != demoPhoneRepositoryName || repository.Access != "rw" || repository.State != "active" || repository.OwnerRealmID != f.realmID {
		t.Fatalf("repository=%+v", repository)
	}
	// What the phone's own channel would resolve, not just what the view says.
	resolved, err := clientviewMobileAuthority{ServiceWorkingCopy: f.serviceWC, RepositoriesRoot: f.repositoriesRoot}.Resolve(context.Background(), clientID, repository.RepoID)
	if err != nil || resolved.Access != "rw" || resolved.SharedWrite {
		t.Fatalf("resolved=%+v err=%v", resolved, err)
	}

	repositoryPath := filepath.Join(f.repositoriesRoot, repository.RepoID)
	raw, err := os.ReadFile(filepath.Join(repositoryPath, "hooks", "filees-realm-quota.json"))
	if err != nil {
		t.Fatal(err)
	}
	var marker repoworker.RealmQuotaMarker
	if err := json.Unmarshal(raw, &marker); err != nil || marker.RealmID != f.realmID || marker.QuotaBytes != serverconfig.DemoPhoneRealmQuota {
		t.Fatalf("marker=%+v err=%v, want the phone quota", marker, err)
	}

	reader := mobileworker.SVNReader{}
	youngest, err := reader.Youngest(context.Background(), repositoryPath)
	if err != nil || youngest != 1 {
		t.Fatalf("youngest=%d err=%v, want the sample commit", youngest, err)
	}
	var sample bytes.Buffer
	if _, _, err := reader.Cat(context.Background(), repositoryPath, demoPhoneSampleName, youngest, &sample); err != nil || sample.String() != demoPhoneSampleText {
		t.Fatalf("sample=%q err=%v", sample.String(), err)
	}

	// A phone that lost the answer repeats the finish: nothing is created twice.
	var replayOut, replayErr bytes.Buffer
	if code := runMobileFinishWorkerWithGuard(f.configPath, guard, []string{operationID, clientID}, &replayOut, &replayErr); code != ExitOK {
		t.Fatalf("replay code=%d stderr=%s", code, replayErr.String())
	}
	replayed, err := clientview.Load(filepath.Join(f.serviceWC, "clients", clientID, "view.json"))
	if err != nil || len(replayed.Repositories) != 1 || replayed.Generation != view.Generation {
		t.Fatalf("replayed view=%+v err=%v", replayed, err)
	}
	if youngest, err = reader.Youngest(context.Background(), repositoryPath); err != nil || youngest != 1 {
		t.Fatalf("youngest=%d err=%v after the replay", youngest, err)
	}
	// A phone returning to its live demo starts from proof, which must still pass.
	var returnOut, returnErr bytes.Buffer
	if code := runMobileProofWorker(f.configPath, []string{operationID, clientID}, &returnOut, &returnErr); code != ExitOK {
		t.Fatalf("return proof code=%d stderr=%s", code, returnErr.String())
	}

	config, err := serverconfig.LoadFor(f.configPath, serverconfig.SecretActivation|serverconfig.SecretOTP)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := newRealmRemovalRuntime(config)
	if err != nil {
		t.Fatal(err)
	}
	// A desktop realm's two hours are long past; the phone's week is not.
	result, err := reapExpiredDemoRealms(context.Background(), runtime, config.Demo, config.Activation, time.Now().Add(6*24*time.Hour))
	if err != nil || len(result.Expired) != 0 {
		t.Fatalf("reap inside the phone TTL: result=%+v err=%v", result, err)
	}
	result, err = reapExpiredDemoRealms(context.Background(), runtime, config.Demo, config.Activation, time.Now().Add(8*24*time.Hour))
	if err != nil || len(result.Removed) != 1 || result.Removed[0] != f.realmID {
		t.Fatalf("reap after the phone TTL: result=%+v err=%v", result, err)
	}
	if _, err := os.Lstat(repositoryPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the sample repository outlived its realm: %v", err)
	}
}
