//go:build !windows

package onboarding

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

const demoPhoneTTL = 7 * 24 * time.Hour

func (f *demoFixture) phoneAdmission() DemoAdmission {
	admission := f.admission()
	admission.PhoneRealmTTL, admission.PhoneRealmQuota = demoPhoneTTL, 100<<20
	admission.PhoneRealmLimit, admission.PhoneAddressLimit = 20, 3
	return admission
}

func (f *demoFixture) takePhone(uid, ip string) (string, string, *DemoRefusal) {
	f.t.Helper()
	requestID := uuid.NewString()
	token, err := f.store.TakeDemoPhone(uid, ip, requestID, f.phoneAdmission())
	var refusal *DemoRefusal
	if errors.As(err, &refusal) {
		return "", requestID, refusal
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return token, requestID, nil
}

// activatePhone follows the same path as a real phone up to the activated state
// the admission reads; the publish chain itself is covered elsewhere.
func (f *demoFixture) activatePhone(token, requestID string) {
	f.t.Helper()
	if _, err := f.store.AuthenticateOTP(token); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.ClaimAuthorizedMobilePush(token, testBarePublicKey(f.t), "SHA256:test"); err != nil {
		f.t.Fatal(err)
	}
	f.activate(TakeReceipt{OnboardingRequestID: requestID})
}

func TestDemoPhoneTokenFollowsTheOrdinaryPairingPath(t *testing.T) {
	f := newDemoFixture(t)
	uid := uuid.NewString()
	token, requestID, refusal := f.takePhone(uid, "203.0.113.7")
	if refusal != nil || token == "" {
		t.Fatalf("token=%q refusal=%+v", token, refusal)
	}
	bundle, err := f.store.readBundlePathLocked(f.store.operationPath(requestID))
	if err != nil {
		t.Fatal(err)
	}
	op := bundle.Operation
	if op.ApprovedPolicy.Kind != KindMobile || op.ApprovedPolicy.RealmID == "" || op.State != OperationAwaitingTunnel {
		t.Fatalf("operation=%+v, want a mobile operation for its own realm", op)
	}
	if bundle.DemoOrigin == nil || !bundle.DemoOrigin.Phone || bundle.DemoOrigin.EmailHash != "" {
		t.Fatalf("origin=%+v, want a phone origin without a mailbox", bundle.DemoOrigin)
	}
	raw, _ := json.Marshal(bundle)
	if strings.Contains(string(raw), uid) || strings.Contains(string(raw), "203.0.113.7") {
		t.Fatal("the installation or address was stored in the clear")
	}
	if outbox, err := f.store.ListOutbox(); err != nil || len(outbox) != 0 {
		t.Fatalf("phone demo queued mail: outbox=%v err=%v", outbox, err)
	}
	if _, err := f.store.AuthenticateOTP(token); err != nil {
		t.Fatal(err)
	}
	grant, err := f.store.ClaimAuthorizedMobilePush(token, testBarePublicKey(t), "SHA256:test")
	if err != nil || grant.RealmID != op.ApprovedPolicy.RealmID || grant.Kind != KindMobile {
		t.Fatalf("grant=%+v err=%v", grant, err)
	}
}

func TestDemoPhoneRetryReplacesAnUnusedToken(t *testing.T) {
	f := newDemoFixture(t)
	uid := uuid.NewString()
	first, _, _ := f.takePhone(uid, "203.0.113.7")
	second, _, refusal := f.takePhone(uid, "203.0.113.7")
	if refusal != nil || second == "" || second == first {
		t.Fatalf("second=%q refusal=%+v, want a replacement token", second, refusal)
	}
	if _, err := f.store.AuthenticateOTP(first); err == nil {
		t.Fatal("the replaced token still authenticates")
	}
	if _, err := f.store.AuthenticateOTP(second); err != nil {
		t.Fatalf("replacement token: %v", err)
	}
	// Now the phone is mid-pairing: a new token would strand it.
	_, _, refusal = f.takePhone(uid, "203.0.113.7")
	if refusal == nil || refusal.Code != DemoRefusedPending {
		t.Fatalf("refusal=%+v, want pending during pairing", refusal)
	}
	if count := f.demoOperations(); count != 1 {
		t.Fatalf("operations=%d, want one per installation", count)
	}
}

func (f *demoFixture) demoOperations() int {
	f.t.Helper()
	operations, err := filepath.Glob(filepath.Join(f.store.root, operationsDir, "*"+jsonSuffix))
	if err != nil {
		f.t.Fatal(err)
	}
	return len(operations)
}

func TestDemoPhoneInstallationGetsOneRealmThenWaitsOutTheRecord(t *testing.T) {
	f := newDemoFixture(t)
	uid := uuid.NewString()
	token, requestID, _ := f.takePhone(uid, "203.0.113.7")
	f.activatePhone(token, requestID)

	_, _, refusal := f.takePhone(uid, "203.0.113.7")
	if refusal == nil || refusal.Code != DemoPhoneActive || refusal.RetryAfterMinutes() != 0 {
		t.Fatalf("live realm: refusal=%+v, want %s", refusal, DemoPhoneActive)
	}
	// A desktop demo counts by its own, much shorter TTL; the phone must not.
	*f.now = f.now.Add(demoPhoneTTL - time.Minute)
	if _, _, refusal = f.takePhone(uid, "203.0.113.7"); refusal == nil || refusal.Code != DemoPhoneActive {
		t.Fatalf("just before the end: refusal=%+v", refusal)
	}
	*f.now = f.now.Add(2 * time.Minute)
	if _, _, refusal = f.takePhone(uid, "198.51.100.9"); refusal == nil || refusal.Code != DemoRefusedInstallation || refusal.RetryAfterMinutes() != 0 {
		t.Fatalf("after the end: refusal=%+v, want final %s", refusal, DemoRefusedInstallation)
	}
	// The record is kept for the retention, not for the end of time: this is
	// the owner's "permanently" (implementation notes (not distributed)).
	*f.now = f.now.Add(DemoRecordRetention - 2*time.Minute)
	if deleted, err := f.store.PruneDemoRecords(2*time.Hour, demoPhoneTTL, DemoRecordRetention); err != nil || deleted != 0 {
		t.Fatalf("pruned early: deleted=%d err=%v", deleted, err)
	}
	*f.now = f.now.Add(2 * time.Minute)
	if deleted, err := f.store.PruneDemoRecords(2*time.Hour, demoPhoneTTL, DemoRecordRetention); err != nil || deleted != 1 {
		t.Fatalf("not pruned: deleted=%d err=%v", deleted, err)
	}
	if token, _, refusal = f.takePhone(uid, "203.0.113.7"); refusal != nil || token == "" {
		t.Fatalf("after the retention: token=%q refusal=%+v, want a fresh start", token, refusal)
	}
}

func TestDemoPhoneAddressAndRealmLimits(t *testing.T) {
	f := newDemoFixture(t)
	for range 3 {
		if _, _, refusal := f.takePhone(uuid.NewString(), "203.0.113.7"); refusal != nil {
			t.Fatalf("refusal=%+v within the address limit", refusal)
		}
	}
	if _, _, refusal := f.takePhone(uuid.NewString(), "203.0.113.7"); refusal == nil || refusal.Code != DemoRefusedAddress || refusal.RetryAfterMinutes() <= 0 {
		t.Fatalf("refusal=%+v, want the address limit with a wait", refusal)
	}
	if _, _, refusal := f.takePhone(uuid.NewString(), "198.51.100.1"); refusal != nil {
		t.Fatalf("refusal=%+v from another address", refusal)
	}
}

func TestDemoPhoneLimitBoundsLiveRealmsAcrossAddresses(t *testing.T) {
	f := newDemoFixture(t)
	addresses := []string{"198.51.100.1", "198.51.100.2", "198.51.100.3", "198.51.100.4", "198.51.100.5", "198.51.100.6", "198.51.100.7"}
	for i := range 20 {
		if _, _, refusal := f.takePhone(uuid.NewString(), addresses[i%len(addresses)]); refusal != nil {
			t.Fatalf("phone %d refused: %+v", i, refusal)
		}
	}
	if _, _, refusal := f.takePhone(uuid.NewString(), "203.0.113.200"); refusal == nil || refusal.Code != DemoRefusedCapacity {
		t.Fatalf("refusal=%+v, want the realm limit", refusal)
	}
}

// The phone demo must not take the desktop demo down with it: another phone on
// the same address does not block a desktop, and only the phone's own quota is
// reserved for the phone's own lifetime.
func TestDemoPhoneAndDesktopDemoShareOnlyTheVolume(t *testing.T) {
	f := newDemoFixture(t)
	takeDesktop := func(ip string) *DemoRefusal {
		t.Helper()
		_, err := f.store.TakeDemo("reviewer@example.test", uuid.NewString(), ip, uuid.NewString(), f.phoneAdmission())
		var refusal *DemoRefusal
		if err != nil && !errors.As(err, &refusal) {
			t.Fatal(err)
		}
		return refusal
	}
	token, requestID, _ := f.takePhone(uuid.NewString(), "203.0.113.7")
	f.activatePhone(token, requestID)
	if refusal := takeDesktop("203.0.113.7"); refusal != nil {
		t.Fatalf("desktop refused by a phone on its address: %+v", refusal)
	}

	f = newDemoFixture(t)
	token, requestID, _ = f.takePhone(uuid.NewString(), "203.0.113.7")
	f.activatePhone(token, requestID)
	f.free = (1 << 30) + (100 << 20) - 1
	if refusal := takeDesktop("198.51.100.9"); refusal == nil || refusal.Code != DemoRefusedCapacity {
		t.Fatalf("refusal=%+v, want capacity with one live phone realm", refusal)
	}
	f.free = (1 << 30) + (100 << 20)
	if refusal := takeDesktop("198.51.100.9"); refusal != nil {
		t.Fatalf("refusal=%+v, a phone realm reserves only its own quota", refusal)
	}
}

func TestDemoPhoneRefusesWithoutSpace(t *testing.T) {
	f := newDemoFixture(t)
	f.free = (100 << 20) - 1
	if _, _, refusal := f.takePhone(uuid.NewString(), "203.0.113.7"); refusal == nil || refusal.Code != DemoRefusedCapacity {
		t.Fatalf("refusal=%+v, want capacity", refusal)
	}
}

func TestDemoPhoneRequestWireShape(t *testing.T) {
	uid, requestID := uuid.NewString(), uuid.NewString()
	raw := `{"schema":"` + DemoPhoneRequestSchema + `","installation_uid":"` + uid + `","onboarding_request_id":"` + requestID + `"}`
	request, err := DecodeOnboardRequest(strings.NewReader(raw))
	if err != nil || request.InstallationUID != uid {
		t.Fatalf("request=%+v err=%v", request, err)
	}
	for name, invalid := range map[string]string{
		"no installation": `{"schema":"` + DemoPhoneRequestSchema + `","onboarding_request_id":"` + requestID + `"}`,
		"with a mailbox":  `{"schema":"` + DemoPhoneRequestSchema + `","email":"a@example.test","installation_uid":"` + uid + `","onboarding_request_id":"` + requestID + `"}`,
		"not a uuid":      `{"schema":"` + DemoPhoneRequestSchema + `","installation_uid":"phone","onboarding_request_id":"` + requestID + `"}`,
	} {
		if _, err := DecodeOnboardRequest(strings.NewReader(invalid)); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	var response OnboardResponse
	if err := json.NewDecoder(bytes.NewReader(EncodeDemoPhoneResponse(requestID, "TOKEN"))).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.Status != "accepted" || response.PairingToken != "TOKEN" || response.OnboardingRequestID != requestID {
		t.Fatalf("response=%+v", response)
	}
	if err := json.NewDecoder(bytes.NewReader(EncodeDemoRefusal(requestID, &DemoRefusal{Code: DemoPhoneActive}))).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.Status != DemoPhoneActive || response.RetryAfterMinutes != 0 {
		t.Fatalf("refusal=%+v", response)
	}
}
