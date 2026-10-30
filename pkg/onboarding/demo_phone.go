package onboarding

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// TakeDemoPhone answers a phone that read the public demo QR code
// (implementation notes (not distributed)). The code carries no secret; the
// installation is the gate. A new installation gets a pairing token for a new
// realm, and from there the phone follows the ordinary pairing path.
//
// One installation has one realm: while it lives the phone is told so and
// reconnects with its key, and after it the installation is refused until the
// record is pruned (DemoRecordRetention). A token is only stored hashed, so a
// retry before the phone used it issues a replacement rather than repeating it.
func (s *Files) TakeDemoPhone(installationUID, clientIP, requestID string, admission DemoAdmission) (string, error) {
	if err := s.requireAreas(AreaAll); err != nil {
		return "", err
	}
	if err := s.requireOTP(); err != nil {
		return "", err
	}
	if !validDemoInstallationUID(installationUID) {
		return "", errors.New("installation_uid must be a UUID")
	}
	if _, err := netip.ParseAddr(clientIP); err != nil {
		return "", errors.New("demo client address is invalid")
	}
	if _, err := uuid.Parse(requestID); err != nil {
		return "", errors.New("onboarding_request_id must be a UUID")
	}
	if admission.PhoneRealmTTL <= 0 || admission.PhoneRealmQuota <= 0 || admission.PhoneRealmLimit <= 0 || admission.PhoneAddressLimit <= 0 || admission.RealmTTL <= 0 || admission.RealmQuota <= 0 || admission.FreeBytes == nil {
		return "", errors.New("demo phone admission is incomplete")
	}
	origin := DemoOrigin{Schema: DemoOriginSchema, IPHash: s.demoHash("ip", clientIP), UIDHash: s.demoHash("uid", installationUID), Phone: true}
	realmID, err := randomUUID(s.random)
	if err != nil {
		return "", err
	}
	operationID, err := randomUUID(s.random)
	if err != nil {
		return "", err
	}
	clientID, err := randomUUID(s.random)
	if err != nil {
		return "", err
	}
	token, locator, err := generateOTP(s.random)
	if err != nil {
		return "", err
	}
	err = s.withLock(func() error {
		if err := s.recoverClaimsLocked(); err != nil {
			return err
		}
		now := s.clock.Now().UTC()
		pendingPath, refusal, err := s.demoPhoneAdmitLocked(origin, admission, now)
		if err != nil {
			return err
		}
		if refusal != nil {
			return refusal
		}
		if pendingPath != "" {
			bundle, err := s.readBundlePathLocked(pendingPath)
			if err != nil {
				return err
			}
			bundle.Operation.OTPHash, bundle.Operation.OTPLocator = s.hashOTP(token), locator
			bundle.Operation.AttemptsLeft = s.otpAttempts
			bundle.Operation.ExpiresAt = now.Add(s.mobilePairingTTL)
			bundle.addAudit("demo_phone_token_reissued", "filees-onboard", now)
			return atomicWriteJSON(pendingPath, bundle)
		}
		path := s.operationPath(requestID)
		if existing, err := s.readBundlePathLocked(path); err == nil {
			if existing.DemoOrigin == nil || existing.DemoOrigin.UIDHash != origin.UIDHash {
				return ErrRequestConflict
			}
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		op := Operation{
			Schema: OperationSchema, OperationID: operationID, ClientID: clientID, OnboardingRequestID: requestID,
			OTPHash: s.hashOTP(token), OTPLocator: locator, ApprovedPolicy: Policy{RealmID: realmID, Kind: KindMobile},
			AttemptsLeft: s.otpAttempts, State: OperationAwaitingTunnel, CreatedAt: now, ExpiresAt: now.Add(s.mobilePairingTTL),
		}
		origin.CreatedAt = now
		bundle := Bundle{Schema: BundleSchema, Operation: op, DemoOrigin: &origin}
		bundle.addAudit("demo_phone_onboarding_started", "filees-onboard", now)
		if err := atomicWriteJSON(path, bundle); err != nil {
			return err
		}
		return syncDirectory(filepath.Join(s.root, operationsDir))
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// demoPhoneAdmitLocked answers either a refusal, or the path of this
// installation's pairing still waiting for its token, or neither for a new
// realm. Only the limits of the phone demo apply: the installation, the number
// of live phone realms overall and per address, and the space on the volume.
func (s *Files) demoPhoneAdmitLocked(origin DemoOrigin, admission DemoAdmission, now time.Time) (string, *DemoRefusal, error) {
	paths, err := filepath.Glob(filepath.Join(s.root, operationsDir, "*"+jsonSuffix))
	if err != nil {
		return "", nil, err
	}
	var (
		pendingPath   string
		reserved      int64
		phones        int
		fromAddress   int
		nextFree      time.Time
		nextPhone     time.Time
		nextAtAddress time.Time
	)
	earliest := func(current, candidate time.Time) time.Time {
		if current.IsZero() || candidate.Before(current) {
			return candidate
		}
		return current
	}
	for _, path := range paths {
		if strings.HasPrefix(filepath.Base(path), claimPrefix) {
			continue
		}
		bundle, err := s.readBundlePathLocked(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrNotFound) {
				continue
			}
			return "", nil, err
		}
		if bundle.DemoOrigin == nil {
			continue
		}
		op, other := bundle.Operation, bundle.DemoOrigin
		lifetime, quota := admission.footprint(other)
		var occupiedUntil time.Time
		switch {
		case op.ActivatedAt != nil:
			realmEnd := op.ActivatedAt.UTC().Add(lifetime)
			if other.Phone && other.UIDHash == origin.UIDHash {
				if now.Before(realmEnd) {
					return "", &DemoRefusal{Code: DemoPhoneActive}, nil
				}
				return "", &DemoRefusal{Code: DemoRefusedInstallation}, nil
			}
			occupiedUntil = realmEnd.Add(admission.ReapGrace)
		case now.Before(op.ExpiresAt) && op.State != OperationExpired && op.State != OperationOTPExhausted:
			if other.Phone && other.UIDHash == origin.UIDHash {
				if op.State != OperationAwaitingTunnel {
					// The phone is already pairing; a new token would strand it.
					return "", &DemoRefusal{Code: DemoRefusedPending, RetryAfter: op.ExpiresAt.Sub(now)}, nil
				}
				pendingPath = path
				continue
			}
			occupiedUntil = op.ExpiresAt
		}
		if !now.Before(occupiedUntil) {
			continue
		}
		reserved += quota
		nextFree = earliest(nextFree, occupiedUntil)
		if other.Phone {
			phones++
			nextPhone = earliest(nextPhone, occupiedUntil)
			if other.IPHash == origin.IPHash {
				fromAddress++
				nextAtAddress = earliest(nextAtAddress, occupiedUntil)
			}
		}
	}
	if pendingPath != "" {
		return pendingPath, nil, nil
	}
	if fromAddress >= admission.PhoneAddressLimit {
		return "", &DemoRefusal{Code: DemoRefusedAddress, RetryAfter: nextAtAddress.Sub(now)}, nil
	}
	if phones >= admission.PhoneRealmLimit {
		return "", &DemoRefusal{Code: DemoRefusedCapacity, RetryAfter: nextPhone.Sub(now)}, nil
	}
	free, err := admission.FreeBytes()
	if err != nil {
		return "", nil, err
	}
	if free < reserved+admission.PhoneRealmQuota {
		until := nextFree
		if until.IsZero() {
			// Nothing of ours holds the space; the volume is simply full.
			until = now.Add(time.Hour)
		}
		return "", &DemoRefusal{Code: DemoRefusedCapacity, RetryAfter: until.Sub(now)}, nil
	}
	return "", nil, nil
}
