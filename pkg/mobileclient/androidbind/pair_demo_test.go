package androidbind

import (
	"bytes"
	"encoding/json"
	"testing"

	"filees/pkg/onboarding"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

// Answers come from pkg/onboarding's own encoders and the request goes through
// its own decoder, so the phone's mirrored wire shape cannot drift unnoticed.
func demoDoor(t *testing.T, encode func(requestID string) []byte) func([]byte) []byte {
	t.Helper()
	return func(raw []byte) []byte {
		request, err := onboarding.DecodeOnboardRequest(bytes.NewReader(raw))
		if err != nil {
			t.Errorf("the server would refuse this request: %v (%s)", err, raw)
			return nil
		}
		return encode(request.OnboardingRequestID)
	}
}

func TestPairDemoGetsItsTokenFromTheServer(t *testing.T) {
	hostSigner := generateEd25519(t)
	f := &fakePairingServer{hostSigner: hostSigner, wantToken: "ABCDEFGH-IJKLMNOPQRSTUVWX"}
	f.demoAnswer = demoDoor(t, func(requestID string) []byte { return onboarding.EncodeDemoPhoneResponse(requestID, f.wantToken) })
	addr := startFakePairingServer(t, f)
	uid := uuid.NewString()

	raw, err := PairDemoJSON(t.TempDir(), addr, string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey())), uid)
	if err != nil {
		t.Fatal(err)
	}
	var result DemoPairResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil || result.Status != "paired" {
		t.Fatalf("result=%+v err=%v raw=%s", result, err, raw)
	}
	want := []string{"filees onboard-v1", "filees mobile-onboard-v1", "filees-mobile-proof/v1", "filees-mobile-finish/v1"}
	if got := f.commands(); !equalStrings(got, want) {
		t.Fatalf("server saw commands=%v, want %v", got, want)
	}
	request, err := onboarding.DecodeOnboardRequest(bytes.NewReader(f.demoRequest))
	if err != nil || request.InstallationUID != uid || request.Schema != onboarding.DemoPhoneRequestSchema {
		t.Fatalf("request=%+v err=%v", request, err)
	}
	if f.lastPushedToken() != f.wantToken {
		t.Fatalf("pushed token=%q", f.lastPushedToken())
	}
}

func TestPairDemoReportsARefusalWithoutPairing(t *testing.T) {
	hostSigner := generateEd25519(t)
	f := &fakePairingServer{hostSigner: hostSigner}
	f.demoAnswer = demoDoor(t, func(requestID string) []byte {
		return onboarding.EncodeDemoRefusal(requestID, &onboarding.DemoRefusal{Code: onboarding.DemoRefusedInstallation})
	})
	addr := startFakePairingServer(t, f)

	raw, err := PairDemoJSON(t.TempDir(), addr, string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey())), uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	var result DemoPairResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil || result.Status != onboarding.DemoRefusedInstallation {
		t.Fatalf("result=%+v err=%v raw=%s", result, err, raw)
	}
	if got := f.commands(); !equalStrings(got, []string{"filees onboard-v1"}) {
		t.Fatalf("server saw commands=%v, want only the door", got)
	}
}

// A device the server already knows is resuming or returning to a live demo: it
// must not count as a new request at the door, which would refuse it.
func TestPairDemoReturnsWithoutAskingTheDoor(t *testing.T) {
	hostSigner := generateEd25519(t)
	f := &fakePairingServer{hostSigner: hostSigner}
	f.demoAnswer = func([]byte) []byte {
		t.Error("the door was asked")
		return nil
	}
	addr := startFakePairingServer(t, f)
	storeDir := t.TempDir()
	ident, err := loadOrCreateIdentity(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.provenKey = ident.signer.PublicKey()
	f.mu.Unlock()

	raw, err := PairDemoJSON(storeDir, addr, string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey())), uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	var result DemoPairResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil || result.Status != "paired" {
		t.Fatalf("result=%+v err=%v raw=%s", result, err, raw)
	}
}
