package onboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"filees/pkg/sshbootstrap"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

// These mirror pkg/deploy and pkg/onboarding's onboarding wire shape; a test
// holds them against pkg/onboarding's own decoder. Not imported directly, for
// the same reason as tunnelUser in onboard.go.
const (
	onboardUser           = "_filees-onboard"
	onboardCommand        = "filees onboard-v1"
	demoPhoneSchema       = "filees.onboard-request/demo-phone-v1"
	onboardResponseSchema = "filees.onboard-response/v3"

	// DemoPhoneAccepted is the status of an answer that carries a pairing token.
	// Any other status is the demo server's refusal code.
	DemoPhoneAccepted = "accepted"
)

type demoPhoneRequest struct {
	Schema              string `json:"schema"`
	InstallationUID     string `json:"installation_uid"`
	OnboardingRequestID string `json:"onboarding_request_id"`
}

// DemoPhoneAnswer is a demo server's answer to a phone that read its public QR
// code: a pairing token, or why there is none.
type DemoPhoneAnswer struct {
	Schema              string `json:"schema"`
	Status              string `json:"status"`
	OnboardingRequestID string `json:"onboarding_request_id"`
	WorkerPublicKey     string `json:"worker_public_key"`
	AssignedReversePort uint16 `json:"assigned_reverse_port"`
	RetryAfterMinutes   int    `json:"retry_after_minutes,omitempty"`
	PairingToken        string `json:"pairing_token,omitempty"`
}

// RequestDemoPhoneToken asks a demo server for a pairing token for this
// installation (Files.TakeDemoPhone). A refusal is an answer, not an error.
func RequestDemoPhoneToken(ctx context.Context, cfg PairingConfig, installationUID string) (DemoPhoneAnswer, error) {
	hostKey, timeout, err := cfg.validate()
	if err != nil {
		return DemoPhoneAnswer{}, err
	}
	signer, err := sshbootstrap.Signer()
	if err != nil {
		return DemoPhoneAnswer{}, err
	}
	requestID := uuid.NewString()
	payload, err := json.Marshal(demoPhoneRequest{Schema: demoPhoneSchema, InstallationUID: installationUID, OnboardingRequestID: requestID})
	if err != nil {
		return DemoPhoneAnswer{}, fmt.Errorf("onboard: encode demo request: %w", err)
	}
	config := &ssh.ClientConfig{
		User:              onboardUser,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
		HostKeyCallback:   pinnedHostKey(hostKey),
		Timeout:           timeout,
	}
	var answer DemoPhoneAnswer
	if err := dialExecInto(ctx, cfg.Address, timeout, config, onboardCommand, append(payload, '\n'), &answer); err != nil {
		return DemoPhoneAnswer{}, err
	}
	if answer.Schema != onboardResponseSchema || answer.OnboardingRequestID != requestID || answer.Status == "" {
		return DemoPhoneAnswer{}, errors.New("onboard: demo answer does not match the request")
	}
	if answer.Status == DemoPhoneAccepted && answer.PairingToken == "" {
		return DemoPhoneAnswer{}, errors.New("onboard: demo answer has no pairing token")
	}
	return answer, nil
}
