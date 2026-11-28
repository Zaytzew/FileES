package activation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"filees/internal/fsdurable"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"filees/internal/storagewatch"
	"filees/pkg/clientview"
	"filees/pkg/onboarding"
	"filees/pkg/realmbranding"
	"filees/pkg/repoworker"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

const (
	RecordSchema  = "filees.activation-record/v1"
	ReceiptSchema = "filees.possession-receipt/v1"
	FormatSchema  = "filees.service-repository/v1"
	RealmSchema   = "filees.realm/v1"
	ClientSchema  = "filees.client-instance/v1"
	ViewSchema    = clientview.Schema
	AuditSchema   = "filees.service-audit/v1"
)

type Config struct {
	// GalleryReaderRealm is set only by a build that serves the reader.
	GalleryReaderRealm string
	Root               string
	ServerDisplayName  string
	// SessionRoot is private runtime state for per-SSH-session leases. It
	// must be outside every SVN working copy and repository. Empty is kept
	// only as a migration fallback to Root/sessions for installations created
	// before supervised sessions existed.
	SessionRoot        string
	AuthorizedKeysFile string
	AuthzFile          string
	// DataAuthzFile is optional for migration compatibility. When configured,
	// publishing a new client rebuilds data-repository authz and view.json from
	// canonical realm grants so a later installation inherits them immediately.
	DataAuthzFile      string
	ServiceWorkingCopy string
	ServiceRepository  string
	RepositoryName     string
	ClientEntryPath    string
	// MobileEntryPath is the forced-command binary bound to Record.Kind ==
	// onboarding.KindMobile installations, alongside ClientEntryPath for
	// everything else. See renderAccessLocked.
	MobileEntryPath string
	SVNBinary       string
	SVNServeBinary  string
	// SingleActivationPerRealm is the demo server's rule: a realm admits
	// exactly one installation, ever. Any record for the realm, revoked
	// included, refuses a second one, so a realm never returns.
	SingleActivationPerRealm bool
	// DemoRealmTTL, when positive, makes every activation publish
	// clients/<id>/demo.json announcing when the realm ends (activated_at plus
	// this TTL), so the client can count down to the removal the demo reaper
	// performs at exactly that instant.
	DemoRealmTTL time.Duration
	// DemoPhoneRealmTTL replaces DemoRealmTTL for a realm activated by a phone,
	// which a demo server only admits through the phone demo.
	DemoPhoneRealmTTL time.Duration
}

type Record struct {
	Schema          string `json:"schema"`
	OperationID     string `json:"operation_id"`
	DeployRequestID string `json:"deploy_request_id"`
	ClientID        string `json:"client_id"`
	RealmID         string `json:"realm_id"`
	// Kind mirrors onboarding.Policy.Kind. Empty (the zero value, including
	// every record persisted before this field existed) means
	// onboarding.KindDesktop.
	Kind string `json:"kind,omitempty"`
	// Repositories carries the mobile pairing initiator's own repository
	// grants (Kind == onboarding.KindMobile only), consumed at publish time
	// by mobileRepositoryEntries to seed the new client's view.json.
	Repositories            []onboarding.MobileRepositoryGrant `json:"repositories,omitempty"`
	InstallationPublicKey   string                             `json:"installation_public_key"`
	InstallationFingerprint string                             `json:"installation_fingerprint"`
	State                   string                             `json:"state"`
	CreatedAt               time.Time                          `json:"created_at"`
	ExpiresAt               time.Time                          `json:"expires_at"`
	ActivatedAt             *time.Time                         `json:"activated_at,omitempty"`
	ServiceRevision         int64                              `json:"service_revision,omitempty"`
	RevokedAt               *time.Time                         `json:"revoked_at,omitempty"`
	RevokeReason            string                             `json:"revoke_reason,omitempty"`
}

type Receipt struct {
	Schema      string    `json:"schema"`
	OperationID string    `json:"operation_id"`
	ClientID    string    `json:"client_id"`
	At          time.Time `json:"at"`
}

type Realm struct {
	Schema    string    `json:"schema"`
	RealmID   string    `json:"realm_id"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
	// Alias is assigned once by the authenticated realm after technical
	// activation. It is intentionally absent until then.
	Alias               string `json:"alias,omitempty"`
	DirectoryVisibility string `json:"directory_visibility,omitempty"`
	// PublicBranding is written by realm.public_branding_set onto the same
	// admin/realms file. Activation must decode it so a later join does not
	// reject an already-branded realm; this path never authors the value.
	PublicBranding *realmbranding.Branding `json:"public_branding,omitempty"`
}

type CommandRunner interface {
	Output(context.Context, string, ...string) ([]byte, error)
}

type ExecRunner struct{}

func (ExecRunner) Output(ctx context.Context, command string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, command, args...).CombinedOutput()
}

type Manager struct {
	config                 Config
	runner                 CommandRunner
	now                    func() time.Time
	serviceWorkingCopyHeld bool
}

// NewUnderServiceWorkingCopyLock is for a dispatcher that already holds
// Root/.service-wc.lock for its complete request. It prevents recursive flock
// acquisition while preserving the global lock order: service-WC, activation.
func NewUnderServiceWorkingCopyLock(config Config, runner CommandRunner) (*Manager, error) {
	manager, err := New(config, runner)
	if err != nil {
		return nil, err
	}
	manager.serviceWorkingCopyHeld = true
	return manager, nil
}

func New(config Config, runner CommandRunner) (*Manager, error) {
	if err := clientview.ValidateServerDisplayName(config.ServerDisplayName); err != nil {
		return nil, fmt.Errorf("activation server_display_name: %w", err)
	}
	for label, path := range map[string]string{
		"root": config.Root, "authorized_keys_file": config.AuthorizedKeysFile,
		"authz_file": config.AuthzFile, "service_working_copy": config.ServiceWorkingCopy,
		"service_repository": config.ServiceRepository, "client_entry_path": config.ClientEntryPath,
		"svn_binary": config.SVNBinary, "svnserve_binary": config.SVNServeBinary,
	} {
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("activation %s must be absolute", label)
		}
	}
	if config.SessionRoot != "" && !filepath.IsAbs(config.SessionRoot) {
		return nil, errors.New("activation session_root must be absolute")
	}
	if config.DataAuthzFile != "" && !filepath.IsAbs(config.DataAuthzFile) {
		return nil, errors.New("activation data_authz_file must be absolute")
	}
	if strings.TrimSpace(config.RepositoryName) == "" || strings.ContainsAny(config.RepositoryName, "/:\r\n[]") {
		return nil, errors.New("activation repository_name is invalid")
	}
	if strings.ContainsAny(config.ClientEntryPath, "\"' \t\r\n") {
		return nil, errors.New("activation client_entry_path cannot require shell quoting")
	}
	if config.MobileEntryPath != "" {
		if !filepath.IsAbs(config.MobileEntryPath) {
			return nil, errors.New("activation mobile_entry_path must be absolute")
		}
		if strings.ContainsAny(config.MobileEntryPath, "\"' \t\r\n") {
			return nil, errors.New("activation mobile_entry_path cannot require shell quoting")
		}
	}
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Manager{config: config, runner: runner, now: time.Now}, nil
}

func (m *Manager) Stage(grant onboarding.ActivationGrant) error {
	canonical, err := validateGrant(grant)
	if err != nil {
		return err
	}
	return withFileLock(filepath.Join(m.config.Root, ".activation.lock"), func() error {
		if err := os.MkdirAll(m.recordsDir(), 0o700); err != nil {
			return err
		}
		if err := os.MkdirAll(m.proofsDir(), 0o700); err != nil {
			return err
		}
		if _, err := m.expireStagedLocked(m.now().UTC()); err != nil {
			return err
		}
		path := m.recordPath(grant.OperationID)
		existing, err := readRecord(path)
		if err == nil {
			if !sameGrant(existing, grant, canonical) {
				return errors.New("activation record conflicts with staged identity")
			}
			return m.renderAccessLocked()
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := m.loadRealmRemovalFence(grant.RealmID); err == nil {
			return errors.New("activation realm is being removed")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if m.config.SingleActivationPerRealm {
			records, err := m.recordsLocked()
			if err != nil {
				return err
			}
			for _, record := range records {
				if record.RealmID == grant.RealmID {
					return ErrRealmAlreadyActivated
				}
			}
		}
		now := m.now().UTC()
		record := Record{
			Schema: RecordSchema, OperationID: grant.OperationID, DeployRequestID: grant.DeployRequestID,
			ClientID: grant.ClientID, RealmID: grant.RealmID, Kind: grant.Kind, Repositories: grant.Repositories, InstallationPublicKey: canonical,
			InstallationFingerprint: grant.InstallationFingerprint, State: "staged", CreatedAt: now,
			ExpiresAt: grant.ExpiresAt.UTC(),
		}
		if err := atomicWriteJSON(path, record, 0o600); err != nil {
			return err
		}
		return m.renderAccessLocked()
	})
}

func (m *Manager) CleanupExpired() (int, error) {
	count := 0
	err := withFileLock(filepath.Join(m.config.Root, ".activation.lock"), func() error {
		var err error
		count, err = m.expireStagedLocked(m.now().UTC())
		if err != nil {
			return err
		}
		return m.renderAccessLocked()
	})
	return count, err
}

// CleanupOrphanedSessionLeases removes only leases whose private revoke FIFO
// has no reader. It shares the activation lock with ClaimSession, so a lease
// cannot be observed between publishing its directory and opening its FIFO.
// No age or PID heuristic participates in the decision.
func (m *Manager) CleanupOrphanedSessionLeases() (int, error) {
	count := 0
	err := withFileLock(filepath.Join(m.config.Root, ".activation.lock"), func() error {
		var err error
		count, err = cleanupOrphanedSessionLeases(m.sessionRoot())
		return err
	})
	return count, err
}

func (m *Manager) expireStagedLocked(now time.Time) (int, error) {
	records, err := m.recordsLocked()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, record := range records {
		if record.State != "staged" || now.Before(record.ExpiresAt) {
			continue
		}
		record.State = "expired"
		if err := atomicWriteJSON(m.recordPath(record.OperationID), record, 0o600); err != nil {
			return count, err
		}
		_ = os.Remove(m.receiptPath(record.OperationID))
		count++
	}
	return count, nil
}

// RecordProof is called only by the per-key forced command after sshd has
// authenticated the staged installation key.
func (m *Manager) RecordProof(operationID, clientID string) error {
	if _, err := uuid.Parse(operationID); err != nil {
		return errors.New("proof operation_id must be a UUID")
	}
	if _, err := uuid.Parse(clientID); err != nil {
		return errors.New("proof client_id must be a UUID")
	}
	return withFileLock(filepath.Join(m.config.Root, ".activation.lock"), func() error {
		_, err := m.recordProofLocked(operationID, clientID)
		return err
	})
}

// ClaimSession records possession when required and creates a private
// supervised-session lease while holding the same lock as Revoke. Therefore a
// revoke either sees this lease and signals it, or wins the lock first and
// prevents the session from being admitted.
func (m *Manager) ClaimSession(operationID, clientID string) (*SessionLease, error) {
	if _, err := uuid.Parse(operationID); err != nil {
		return nil, errors.New("session operation_id must be a UUID")
	}
	if _, err := uuid.Parse(clientID); err != nil {
		return nil, errors.New("session client_id must be a UUID")
	}
	var lease *SessionLease
	err := withFileLock(filepath.Join(m.config.Root, ".activation.lock"), func() error {
		if err := (storagewatch.Gate{Root: m.config.Root}).CheckInstallationAdmission(); err != nil {
			return err
		}
		record, err := m.recordProofLocked(operationID, clientID)
		if err != nil {
			return err
		}
		if record.State != "active" && record.State != "staged" {
			return errors.New("session record is not active")
		}
		lease, err = createSessionLease(m.sessionRoot(), SessionMetadata{
			OperationID: operationID,
			ClientID:    clientID,
			RealmID:     record.RealmID,
			StartedAt:   m.now().UTC(),
		})
		return err
	})
	return lease, err
}

// SessionAllowed is deliberately read-only: record updates are atomic and a
// supervisor treats every error or non-live state as a fail-closed result.
func (m *Manager) SessionAllowed(operationID, clientID string) bool {
	record, err := readRecord(m.recordPath(operationID))
	if err != nil || record.ClientID != clientID {
		return false
	}
	if record.State == "active" {
		return true
	}
	return record.State == "staged" && m.now().UTC().Before(record.ExpiresAt)
}

func (m *Manager) recordProofLocked(operationID, clientID string) (Record, error) {
	record, err := readRecord(m.recordPath(operationID))
	if err != nil {
		return Record{}, err
	}
	now := m.now().UTC()
	if record.ClientID != clientID || record.State != "staged" || !now.Before(record.ExpiresAt) {
		if record.ClientID == clientID && record.State == "active" {
			return record, nil
		}
		return Record{}, errors.New("proof does not match one live staged or active client")
	}
	receipt := Receipt{Schema: ReceiptSchema, OperationID: operationID, ClientID: clientID, At: now}
	if err := atomicWriteJSON(m.receiptPath(operationID), receipt, 0o600); err != nil {
		return Record{}, err
	}
	return record, nil
}

func (m *Manager) sessionRoot() string {
	if m.config.SessionRoot != "" {
		return m.config.SessionRoot
	}
	return filepath.Join(m.config.Root, "sessions")
}

func (m *Manager) HasProof(grant onboarding.ActivationGrant) error {
	if !m.now().UTC().Before(grant.ExpiresAt) {
		return errors.New("activation expired before possession proof was finalized")
	}
	receipt, err := readReceipt(m.receiptPath(grant.OperationID))
	if err != nil {
		return err
	}
	if receipt.OperationID != grant.OperationID || receipt.ClientID != grant.ClientID || receipt.At.After(grant.ExpiresAt) {
		return errors.New("possession receipt does not match activation")
	}
	return nil
}

func (m *Manager) Publish(ctx context.Context, grant onboarding.ActivationGrant) (int64, error) {
	canonical, err := validateGrant(grant)
	if err != nil {
		return 0, err
	}
	var revision int64
	err = m.withServiceWorkingCopy(ctx, func() error {
		return withFileLock(filepath.Join(m.config.Root, ".activation.lock"), func() error {
			record, err := readRecord(m.recordPath(grant.OperationID))
			if err != nil {
				return err
			}
			if record.State == "active" && sameGrant(record, grant, canonical) {
				revision = record.ServiceRevision
				return nil
			}
			if err := m.HasProof(grant); err != nil {
				return err
			}
			if record.State != "staged" || !sameGrant(record, grant, canonical) {
				return errors.New("activation record is not publishable")
			}
			receipt, err := readReceipt(m.receiptPath(grant.OperationID))
			if err != nil {
				return err
			}
			revision, err = m.publishServiceFiles(ctx, record, receipt.At.UTC())
			if err != nil {
				return err
			}
			if m.config.DataAuthzFile != "" {
				if err := m.rebuildDataAuthority(ctx); err != nil {
					return err
				}
				viewPath := filepath.Join(m.config.ServiceWorkingCopy, "clients", record.ClientID, "view.json")
				output, err := m.runner.Output(ctx, m.config.SVNBinary, "info", "--show-item", "last-changed-revision", "--non-interactive", "--no-auth-cache", viewPath)
				if err != nil {
					return fmt.Errorf("svn info service grant projection: %w: %s", err, sanitizeOutput(output))
				}
				if latest, parseErr := strconv.ParseInt(strings.TrimSpace(string(output)), 10, 64); parseErr != nil || latest <= 0 {
					return errors.New("svn returned invalid grant projection revision")
				} else if latest > revision {
					revision = latest
				}
			}
			activatedAt := receipt.At.UTC()
			record.State, record.ActivatedAt, record.ServiceRevision = "active", &activatedAt, revision
			if err := atomicWriteJSON(m.recordPath(grant.OperationID), record, 0o600); err != nil {
				return err
			}
			return m.renderAccessLocked()
		})
	})
	return revision, err
}

// RevokeRealm first moves every selected client to revoking under one
// activation lock. That closes the admission barrier for all of the realm
// before publishing individual service revisions or notifying live leases.
func (m *Manager) RevokeRealm(ctx context.Context, realmID, reason string) ([]string, error) {
	if _, err := uuid.Parse(realmID); err != nil {
		return nil, errors.New("revoke realm_id must be a UUID")
	}
	reason, err := validateRevokeReason(reason)
	if err != nil {
		return nil, err
	}
	var targets []string
	err = withFileLock(filepath.Join(m.config.Root, ".activation.lock"), func() error {
		records, err := m.recordsLocked()
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.RealmID != realmID || record.State == "revoked" {
				continue
			}
			if record.State == "staged" || record.State == "active" {
				now := m.now().UTC()
				record.State, record.RevokedAt, record.RevokeReason = "revoking", &now, reason
				if err := atomicWriteJSON(m.recordPath(record.OperationID), record, 0o600); err != nil {
					return err
				}
			} else if record.State != "revoking" || record.RevokeReason != reason || record.RevokedAt == nil {
				return fmt.Errorf("client %s is not revocable from its current state", record.ClientID)
			}
			targets = append(targets, record.ClientID)
		}
		return m.renderAccessLocked()
	})
	if err != nil {
		return nil, err
	}
	for _, clientID := range targets {
		_ = signalSessionLeases(m.sessionRoot(), clientID, "")
	}
	var revoked []string
	for _, clientID := range targets {
		if _, err := m.Revoke(ctx, clientID, reason); err != nil {
			return revoked, fmt.Errorf("revoke client %s: %w", clientID, err)
		}
		revoked = append(revoked, clientID)
	}
	return revoked, nil
}

// ErrRealmAlreadyActivated is the demo refusal of a second installation.
var ErrRealmAlreadyActivated = errors.New("this server allows one activation per realm")

// RealmActivation is when a realm began. Phone says a phone activated it, which
// on a demo server means the phone demo and its own lifetime.
type RealmActivation struct {
	At    time.Time
	Phone bool
}

// RealmActivations returns, for every realm that has ever had an installation
// activated, its earliest activation. Revoked records count: a demo realm's
// lifetime starts at its activation and nothing later resets it.
func (m *Manager) RealmActivations() (map[string]RealmActivation, error) {
	activations := map[string]RealmActivation{}
	err := withFileLock(filepath.Join(m.config.Root, ".activation.lock"), func() error {
		records, err := m.recordsLocked()
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.ActivatedAt == nil {
				continue
			}
			if first, ok := activations[record.RealmID]; !ok || record.ActivatedAt.Before(first.At) {
				activations[record.RealmID] = RealmActivation{At: record.ActivatedAt.UTC(), Phone: record.Kind == onboarding.KindMobile}
			}
		}
		return nil
	})
	return activations, err
}

// ClientRealmActivation resolves the realm of one credential and returns its
// activation, for the SSH entry that knows only the operation and client it was
// invoked with.
func (m *Manager) ClientRealmActivation(operationID, clientID string) (RealmActivation, bool, error) {
	record, err := readRecord(m.recordPath(operationID))
	if err != nil {
		return RealmActivation{}, false, err
	}
	if record.ClientID != clientID {
		return RealmActivation{}, false, errors.New("activation record does not belong to client")
	}
	return m.RealmActivation(record.RealmID)
}

// RealmActivation is RealmActivations for one realm.
func (m *Manager) RealmActivation(realmID string) (RealmActivation, bool, error) {
	activations, err := m.RealmActivations()
	if err != nil {
		return RealmActivation{}, false, err
	}
	activation, ok := activations[realmID]
	return activation, ok, nil
}

// ActiveClientsInRealm returns the immutable client part of a realm-removal
// snapshot. Revoked records are deliberately excluded; staged access is
// included because it is still an active server credential boundary.
func (m *Manager) ActiveClientsInRealm(realmID string) ([]string, error) {
	if _, err := uuid.Parse(realmID); err != nil {
		return nil, errors.New("realm_id must be a UUID")
	}
	var clients []string
	err := withFileLock(filepath.Join(m.config.Root, ".activation.lock"), func() error {
		records, err := m.recordsLocked()
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.RealmID == realmID && (record.State == "staged" || record.State == "active") {
				clients = append(clients, record.ClientID)
			}
		}
		return nil
	})
	return clients, err
}

func (m *Manager) Revoke(ctx context.Context, clientID, reason string) (int64, error) {
	if _, err := uuid.Parse(clientID); err != nil {
		return 0, errors.New("revoke client_id must be a UUID")
	}
	reason, err := validateRevokeReason(reason)
	if err != nil {
		return 0, err
	}
	var revision int64
	signalLease := false
	err = m.withServiceWorkingCopy(ctx, func() error {
		return withFileLock(filepath.Join(m.config.Root, ".activation.lock"), func() error {
			records, err := m.recordsLocked()
			if err != nil {
				return err
			}
			var selected *Record
			for i := range records {
				if records[i].ClientID == clientID {
					if selected != nil {
						return errors.New("multiple activation records for client")
					}
					selected = &records[i]
				}
			}
			if selected == nil {
				return os.ErrNotExist
			}
			record := *selected
			if record.State == "revoked" {
				if record.RevokeReason != reason {
					return errors.New("client was already revoked for a different reason")
				}
				revision = record.ServiceRevision
				signalLease = true
				return nil
			}
			if record.State == "staged" || record.State == "active" {
				now := m.now().UTC()
				record.State, record.RevokedAt, record.RevokeReason = "revoking", &now, reason
				if err := atomicWriteJSON(m.recordPath(record.OperationID), record, 0o600); err != nil {
					return err
				}
			} else if record.State != "revoking" || record.RevokeReason != reason || record.RevokedAt == nil {
				return errors.New("client is not revocable from its current state")
			}
			// Runtime access is removed (or re-removed after a crash) before the
			// public record is changed.
			if err := m.renderAccessLocked(); err != nil {
				return err
			}
			revision, err = m.publishRevocation(ctx, record)
			if err != nil {
				return err
			}
			if err := m.rebuildDataAuthority(ctx); err != nil {
				return err
			}
			record.State, record.ServiceRevision = "revoked", revision
			if err := atomicWriteJSON(m.recordPath(record.OperationID), record, 0o600); err != nil {
				return err
			}
			signalLease = true
			return m.renderAccessLocked()
		})
	})
	if err == nil && signalLease {
		// The durable state transition is the security boundary. FIFO delivery
		// only reduces latency; a failed/open-less lease is reconciled by the
		// supervisor's one-second fail-closed poll.
		_ = signalSessionLeases(m.sessionRoot(), clientID, "")
	}
	return revision, err
}

func (m *Manager) withServiceWorkingCopy(ctx context.Context, fn func() error) error {
	if m.serviceWorkingCopyHeld {
		return fn()
	}
	return repoworker.WithFileLock(filepath.Join(m.config.Root, ".service-wc.lock"), func() error {
		if err := repoworker.ReconcileServiceWorkingCopy(ctx, m.config.SVNBinary, m.config.ServiceWorkingCopy); err != nil {
			return err
		}
		err := fn()
		if err == nil {
			return nil
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return errors.Join(err, repoworker.ReconcileServiceWorkingCopy(cleanupCtx, m.config.SVNBinary, m.config.ServiceWorkingCopy))
	})
}

// ReconcileServerDisplayName advances every active client projection to the
// current view contract and operator-configured server label. One server-side
// technical commit makes the change atomic for all clients. Older clients are
// intentionally not supported after this contract cut.
func (m *Manager) ReconcileServerDisplayName(ctx context.Context) (int, error) {
	updated := 0
	err := m.withServiceWorkingCopy(ctx, func() error {
		return withFileLock(filepath.Join(m.config.Root, ".activation.lock"), func() error {
			records, err := m.recordsLocked()
			if err != nil {
				return err
			}
			now := m.now().UTC()
			paths := make([]string, 0, len(records))
			for _, record := range records {
				if record.State != "active" {
					continue
				}
				viewPath := filepath.Join(m.config.ServiceWorkingCopy, "clients", record.ClientID, "view.json")
				view, changed, err := loadViewForServerDisplayNameUpgrade(viewPath, m.config.ServerDisplayName)
				if err != nil {
					m.rollbackServicePaths(paths...)
					return fmt.Errorf("reconcile server display name for client %s: %w", record.ClientID, err)
				}
				if !changed {
					continue
				}
				view.Generation++
				view.GeneratedAt = now
				if err := view.Validate(); err != nil {
					m.rollbackServicePaths(paths...)
					return fmt.Errorf("reconcile server display name for client %s: %w", record.ClientID, err)
				}
				if err := atomicWriteJSON(viewPath, view, 0o600); err != nil {
					m.rollbackServicePaths(paths...)
					return err
				}
				paths = append(paths, viewPath)
			}
			if len(paths) == 0 {
				return nil
			}
			commitArgs := []string{"commit", "--depth", "empty", "--non-interactive", "--no-auth-cache", "-m", "filees: publish server display name"}
			commitArgs = append(commitArgs, m.serviceCommitTargets(ctx, paths...)...)
			if output, err := m.runner.Output(ctx, m.config.SVNBinary, commitArgs...); err != nil {
				m.rollbackServicePaths(paths...)
				return fmt.Errorf("svn commit server display name: %w: %s", err, sanitizeOutput(output))
			}
			updated = len(paths)
			return nil
		})
	})
	if err != nil {
		return 0, err
	}
	return updated, nil
}

func loadViewForServerDisplayNameUpgrade(viewPath, displayName string) (clientview.View, bool, error) {
	f, err := os.Open(viewPath)
	if err != nil {
		return clientview.View{}, false, err
	}
	defer f.Close()
	decoder := json.NewDecoder(io.LimitReader(f, 1<<20))
	decoder.DisallowUnknownFields()
	var view clientview.View
	if err := decoder.Decode(&view); err != nil {
		return clientview.View{}, false, fmt.Errorf("decode client view: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return clientview.View{}, false, errors.New("client view contains trailing data")
	}
	const previousSchema = "filees.client-view/v1"
	if view.Schema != previousSchema && view.Schema != clientview.Schema {
		return clientview.View{}, false, fmt.Errorf("unsupported client view schema %q", view.Schema)
	}
	changed := view.Schema != clientview.Schema || view.ServerDisplayName != displayName
	view.Schema = clientview.Schema
	view.ServerDisplayName = displayName
	return view, changed, nil
}

func (m *Manager) rebuildDataAuthority(ctx context.Context) error {
	if m.config.DataAuthzFile == "" {
		return nil
	}
	publisher := repoworker.ServicePublisher{
		ServiceWC: m.config.ServiceWorkingCopy, DataAuthzFile: m.config.DataAuthzFile,
		Runner: repoworker.SVNPublishRunner{SVN: m.config.SVNBinary, WorkingCopy: m.config.ServiceWorkingCopy}, Now: m.now,
	}
	return publisher.RebuildGrantAuthority(ctx)
}

func validateRevokeReason(reason string) (string, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 200 || strings.ContainsAny(reason, "\r\n") {
		return "", errors.New("revoke reason must be 1..200 characters on one line")
	}
	return reason, nil
}

func (m *Manager) publishRevocation(ctx context.Context, record Record) (int64, error) {
	clientPath := filepath.Join(m.config.ServiceWorkingCopy, "admin", "clients", record.ClientID+".json")
	auditPath := filepath.Join(m.config.ServiceWorkingCopy, "admin", "audit", record.OperationID+"-revoke.json")
	client := map[string]any{
		"schema": ClientSchema, "client_id": record.ClientID, "realm_id": record.RealmID,
		"kind":       record.Kind,
		"public_key": record.InstallationPublicKey, "fingerprint": record.InstallationFingerprint,
		"state": "revoked", "created_at": record.CreatedAt, "activated_at": record.ActivatedAt,
		"revoked_at": record.RevokedAt, "revoke_reason": record.RevokeReason,
	}
	audit := map[string]any{
		"schema": AuditSchema, "event": "client_revoked", "operation_id": record.OperationID,
		"client_id": record.ClientID, "realm_id": record.RealmID, "reason": record.RevokeReason, "at": record.RevokedAt,
	}
	if err := atomicWriteJSON(clientPath, client, 0o600); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(auditPath), 0o700); err != nil {
		return 0, err
	}
	if err := atomicWriteJSON(auditPath, audit, 0o600); err != nil {
		return 0, err
	}
	if output, err := m.runner.Output(ctx, m.config.SVNBinary, "add", "--force", "--parents", "--non-interactive", "--no-auth-cache", clientPath, auditPath); err != nil {
		m.rollbackServicePaths(clientPath, auditPath)
		return 0, fmt.Errorf("svn add service revoke: %w: %s", err, sanitizeOutput(output))
	}
	message := "filees: revoke client " + record.ClientID
	commitArgs := []string{"commit", "--depth", "empty", "--non-interactive", "--no-auth-cache", "-m", message}
	commitArgs = append(commitArgs, m.serviceCommitTargets(ctx, clientPath, auditPath)...)
	if output, err := m.runner.Output(ctx, m.config.SVNBinary, commitArgs...); err != nil {
		m.rollbackServicePaths(clientPath, auditPath)
		return 0, fmt.Errorf("svn commit service revoke: %w: %s", err, sanitizeOutput(output))
	}
	// The command runner captures stderr as well as stdout. Sandbox/security
	// notices may accompany an otherwise valid numeric --show-item response.
	// Read both published paths: a revision is accepted only if the client
	// record and the audit were committed together, including on retry after
	// a crash between publication and the canonical state transition.
	var revision int64
	for _, path := range []string{clientPath, auditPath} {
		output, err := m.runner.Output(ctx, m.config.SVNBinary, "info", "--show-item", "last-changed-revision", "--non-interactive", "--no-auth-cache", path)
		if err != nil {
			return 0, fmt.Errorf("svn info service revoke: %w: %s", err, sanitizeOutput(output))
		}
		current, err := parseSVNRevisionOutput(output)
		if err != nil || (revision != 0 && revision != current) {
			return 0, fmt.Errorf("svn returned inconsistent revoke revision for %s: %q", filepath.Base(path), sanitizeOutput(output))
		}
		revision = current
	}
	return revision, nil
}

func parseSVNRevisionOutput(output []byte) (int64, error) {
	var revision int64
	for _, line := range strings.Split(string(output), "\n") {
		candidate := strings.TrimSpace(line)
		if candidate == "" {
			continue
		}
		value, err := strconv.ParseInt(candidate, 10, 64)
		if err == nil && value > 0 {
			if revision != 0 {
				return 0, errors.New("ambiguous svn revision output")
			}
			revision = value
		}
	}
	if revision == 0 {
		return 0, errors.New("svn returned invalid revoke revision")
	}
	return revision, nil
}

func (m *Manager) publishServiceFiles(ctx context.Context, record Record, activatedAt time.Time) (int64, error) {
	formatPath := filepath.Join(m.config.ServiceWorkingCopy, "format.json")
	realmPath := filepath.Join(m.config.ServiceWorkingCopy, "admin", "realms", record.RealmID+".json")
	clientPath := filepath.Join(m.config.ServiceWorkingCopy, "admin", "clients", record.ClientID+".json")
	viewPath := filepath.Join(m.config.ServiceWorkingCopy, "clients", record.ClientID, "view.json")
	auditPath := filepath.Join(m.config.ServiceWorkingCopy, "admin", "audit", record.OperationID+".json")
	realm, err := ensureRealm(realmPath, Realm{Schema: RealmSchema, RealmID: record.RealmID, State: "active", CreatedAt: record.CreatedAt})
	if err != nil {
		return 0, err
	}
	client := map[string]any{
		"schema": ClientSchema, "client_id": record.ClientID, "realm_id": record.RealmID,
		"kind":       record.Kind,
		"public_key": record.InstallationPublicKey, "fingerprint": record.InstallationFingerprint,
		"state": "active", "created_at": record.CreatedAt, "activated_at": activatedAt,
	}
	repositories, err := m.mobileRepositoryEntries(record)
	if err != nil {
		return 0, err
	}
	view := map[string]any{
		"schema": ViewSchema, "client_id": record.ClientID, "realm_id": record.RealmID,
		"server_display_name": m.config.ServerDisplayName,
		"generation":          1, "generated_at": activatedAt, "client_role": "normal",
		"capabilities": map[string]any{"can_create_repositories": true},
		"repositories": repositories, "active_operations": []any{},
	}
	if realm.Alias != "" {
		// A ticket-authorized join reuses an existing realm. Its immutable
		// alias is canonical server state and must be present in the new
		// client's very first projection; asking that client to claim it again
		// is both misleading UX and breaks alias-gated operations.
		view["realm_alias"] = realm.Alias
	}
	audit := map[string]any{
		"schema": AuditSchema, "event": "client_activated", "operation_id": record.OperationID,
		"client_id": record.ClientID, "realm_id": record.RealmID, "at": activatedAt,
	}
	format := map[string]any{"schema": FormatSchema, "format_version": 1}
	if err := writeStableBootstrapJSON(formatPath, FormatSchema, format); err != nil {
		return 0, err
	}
	for path, value := range map[string]any{clientPath: client, viewPath: view, auditPath: audit} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return 0, err
		}
		if err := atomicWriteJSON(path, value, 0o600); err != nil {
			return 0, err
		}
	}
	paths := []string{formatPath, realmPath, clientPath, viewPath, auditPath}
	if record.RealmID != "" && record.RealmID == m.config.GalleryReaderRealm && (record.Kind == "" || record.Kind == onboarding.KindDesktop) {
		path := filepath.Join(filepath.Dir(viewPath), clientview.GalleryFileName)
		if err := atomicWriteJSON(path, clientview.GalleryAnnouncement{Schema: clientview.GallerySchema, Reader: []string{clientview.GalleryReader}, Index: []string{}}, 0o600); err != nil {
			return 0, err
		}
		paths = append(paths, path)
	}
	if m.config.DemoRealmTTL > 0 {
		// Same commit as the first view: the client never sees its realm
		// without also seeing when it ends.
		demoPath := filepath.Join(m.config.ServiceWorkingCopy, "clients", record.ClientID, clientview.DemoFileName)
		ttl := m.config.DemoRealmTTL
		if record.Kind == onboarding.KindMobile && m.config.DemoPhoneRealmTTL > 0 {
			ttl = m.config.DemoPhoneRealmTTL
		}
		demo := clientview.Demo{Schema: clientview.DemoSchema, ExpiresAt: activatedAt.Add(ttl).UTC()}
		if err := atomicWriteJSON(demoPath, demo, 0o600); err != nil {
			return 0, err
		}
		paths = append(paths, demoPath)
	}
	args := append([]string{"add", "--force", "--parents", "--non-interactive", "--no-auth-cache"}, paths...)
	if output, err := m.runner.Output(ctx, m.config.SVNBinary, args...); err != nil {
		m.rollbackServicePaths(paths...)
		return 0, fmt.Errorf("svn add service activation: %w: %s", err, sanitizeOutput(output))
	}
	status, err := m.runner.Output(ctx, m.config.SVNBinary, append([]string{"status", "--quiet", "--non-interactive", "--no-auth-cache"}, paths...)...)
	if err != nil {
		return 0, fmt.Errorf("svn status service activation: %w: %s", err, sanitizeOutput(status))
	}
	if len(bytes.TrimSpace(status)) != 0 {
		message := "filees: activate client " + record.ClientID
		commitArgs := []string{"commit", "--depth", "empty", "--non-interactive", "--no-auth-cache", "-m", message}
		commitArgs = append(commitArgs, m.serviceCommitTargets(ctx, paths...)...)
		if output, err := m.runner.Output(ctx, m.config.SVNBinary, commitArgs...); err != nil {
			m.rollbackServicePaths(paths...)
			return 0, fmt.Errorf("svn commit service activation: %w: %s", err, sanitizeOutput(output))
		}
	}
	output, err := m.runner.Output(ctx, m.config.SVNBinary, "info", "--show-item", "last-changed-revision", "--non-interactive", "--no-auth-cache", clientPath)
	if err != nil {
		return 0, fmt.Errorf("svn info service activation: %w: %s", err, sanitizeOutput(output))
	}
	revision, err := strconv.ParseInt(strings.TrimSpace(string(output)), 10, 64)
	if err != nil || revision <= 0 {
		return 0, errors.New("svn returned invalid service revision")
	}
	return revision, nil
}

func (m *Manager) serviceCommitTargets(ctx context.Context, paths ...string) []string {
	wc := filepath.Clean(m.config.ServiceWorkingCopy)
	seen := make(map[string]bool, len(paths)*2)
	var parents []string
	for _, path := range paths {
		for parent := filepath.Dir(path); parent != wc && strings.HasPrefix(parent, wc+string(filepath.Separator)); parent = filepath.Dir(parent) {
			if seen[parent] {
				continue
			}
			status, err := m.runner.Output(ctx, m.config.SVNBinary, "status", "--depth", "empty", "--non-interactive", "--no-auth-cache", parent)
			if err == nil && len(status) > 0 && status[0] == 'A' {
				seen[parent] = true
				parents = append(parents, parent)
			}
		}
	}
	for i, j := 0, len(parents)-1; i < j; i, j = i+1, j-1 {
		parents[i], parents[j] = parents[j], parents[i]
	}
	for _, path := range paths {
		if !seen[path] {
			seen[path] = true
			parents = append(parents, path)
		}
	}
	return parents
}

// rollbackServicePaths is a best-effort failure boundary for service-WC
// publications. It restores only this transaction's explicit paths. Newly
// added files are removed after revert so directory scans cannot mistake a
// failed activation for canonical repository state on the next request.
func (m *Manager) rollbackServicePaths(paths ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for i := len(paths) - 1; i >= 0; i-- {
		path := filepath.Clean(paths[i])
		_, _ = m.runner.Output(ctx, m.config.SVNBinary, "revert", "-R", "--non-interactive", "--no-auth-cache", path)
		status, err := m.runner.Output(ctx, m.config.SVNBinary, "status", "--no-ignore", "--non-interactive", "--no-auth-cache", path)
		if err == nil && len(status) > 0 && (status[0] == '?' || status[0] == 'I') {
			_ = os.RemoveAll(path)
		}
	}
}

func ensureRealm(path string, wanted Realm) (Realm, error) {
	var existing Realm
	err := readStrict(path, RealmSchema, &existing)
	if err == nil {
		if existing.RealmID != wanted.RealmID || existing.State != "active" || existing.CreatedAt.IsZero() {
			return Realm{}, fmt.Errorf("service realm file %s conflicts with approved realm", path)
		}
		return existing, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Realm{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Realm{}, err
	}
	if err := atomicWriteJSON(path, wanted, 0o600); err != nil {
		return Realm{}, err
	}
	return wanted, nil
}

func writeStableBootstrapJSON(path, schema string, value any) error {
	raw, err := os.ReadFile(path)
	if err == nil {
		var existing any
		if err := json.Unmarshal(raw, &existing); err != nil {
			return fmt.Errorf("service bootstrap file %s conflicts with schema %q", path, schema)
		}
		existingCanonical, _ := json.Marshal(existing)
		expectedCanonical, marshalErr := json.Marshal(value)
		if marshalErr != nil || !bytes.Equal(existingCanonical, expectedCanonical) {
			return fmt.Errorf("service bootstrap file %s conflicts with expected %s", path, schema)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicWriteJSON(path, value, 0o600)
}

func (m *Manager) renderAccessLocked() error {
	records, err := m.recordsLocked()
	if err != nil {
		return err
	}
	var keys, authz strings.Builder
	authz.WriteString("[/]\n* =\n\n[/proof]\n")
	for _, record := range records {
		if record.State != "staged" && record.State != "active" {
			continue
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(record.InstallationPublicKey))
		if err != nil {
			return err
		}
		entryPath := m.config.ClientEntryPath
		if record.Kind == onboarding.KindMobile {
			if m.config.MobileEntryPath == "" {
				return fmt.Errorf("activation record %s is kind mobile but mobile_entry_path is not configured", record.ClientID)
			}
			entryPath = m.config.MobileEntryPath
		}
		fmt.Fprintf(&keys, "restrict,command=\"%s %s %s\" %s filees:%s\n", entryPath, record.OperationID, record.ClientID, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), record.ClientID)
		fmt.Fprintf(&authz, "%s = r\n", record.ClientID)
	}
	for _, record := range records {
		if record.State == "active" {
			fmt.Fprintf(&authz, "\n[/clients/%s]\n%s = r\n", record.ClientID, record.ClientID)
		}
	}
	// Alert mailboxes contain operator-addressed, safe text for this realm.
	// Phones and staged installations never acquire SVN access to this channel.
	realms := map[string][]string{}
	for _, record := range records {
		if record.State == "active" && (record.Kind == "" || record.Kind == onboarding.KindDesktop) {
			realms[record.RealmID] = append(realms[record.RealmID], record.ClientID)
		}
	}
	realmIDs := make([]string, 0, len(realms))
	for id := range realms {
		realmIDs = append(realmIDs, id)
	}
	sort.Strings(realmIDs)
	for _, id := range realmIDs {
		fmt.Fprintf(&authz, "\n[/alerts/%s]\n", id)
		for _, client := range realms[id] {
			fmt.Fprintf(&authz, "%s = r\n", client)
		}
	}
	if err := atomicWrite(m.config.AuthorizedKeysFile, []byte(keys.String()), 0o600); err != nil {
		return err
	}
	return atomicWrite(m.config.AuthzFile, []byte(authz.String()), 0o600)
}

func (m *Manager) recordsLocked() ([]Record, error) {
	entries, err := os.ReadDir(m.recordsDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var records []Record
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		record, err := readRecord(filepath.Join(m.recordsDir(), entry.Name()))
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].ClientID < records[j].ClientID })
	return records, nil
}

func validateGrant(grant onboarding.ActivationGrant) (string, error) {
	for label, value := range map[string]string{"operation_id": grant.OperationID, "deploy_request_id": grant.DeployRequestID, "client_id": grant.ClientID, "realm_id": grant.RealmID} {
		if _, err := uuid.Parse(value); err != nil {
			return "", fmt.Errorf("activation %s must be a UUID", label)
		}
	}
	key, comment, options, rest, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(grant.InstallationPublicKey)))
	if err != nil || key.Type() != ssh.KeyAlgoED25519 || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 || comment == "" {
		return "", errors.New("activation key must be one commented Ed25519 public key")
	}
	if ssh.FingerprintSHA256(key) != grant.InstallationFingerprint {
		return "", errors.New("activation key fingerprint mismatch")
	}
	if grant.ExpiresAt.IsZero() {
		return "", errors.New("activation expiry is required")
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " " + comment, nil
}

func sameGrant(record Record, grant onboarding.ActivationGrant, canonical string) bool {
	return record.OperationID == grant.OperationID && record.DeployRequestID == grant.DeployRequestID &&
		record.ClientID == grant.ClientID && record.RealmID == grant.RealmID && record.Kind == grant.Kind &&
		record.InstallationPublicKey == canonical && record.InstallationFingerprint == grant.InstallationFingerprint
}

func readRecord(path string) (Record, error) {
	var record Record
	if err := readStrict(path, RecordSchema, &record); err != nil {
		return Record{}, err
	}
	return record, nil
}

func readReceipt(path string) (Receipt, error) {
	var receipt Receipt
	if err := readStrict(path, ReceiptSchema, &receipt); err != nil {
		return Receipt{}, err
	}
	return receipt, nil
}

func readStrict(path, schema string, value any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(raw) > 64*1024 {
		return errors.New("activation JSON exceeds 64 KiB")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("activation JSON contains trailing data")
	}
	var header struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(raw, &header); err != nil || header.Schema != schema {
		return fmt.Errorf("unexpected activation schema %q", header.Schema)
	}
	return nil
}

func atomicWriteJSON(path string, value any, mode os.FileMode) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, append(raw, '\n'), mode)
}

func atomicWrite(path string, raw []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".activation-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	return fsdurable.SyncDir(filepath.Dir(path))
}

func sanitizeOutput(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if len(text) > 512 {
		text = text[:512]
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || r >= 0x20 {
			return r
		}
		return -1
	}, text)
}

func (m *Manager) recordsDir() string           { return filepath.Join(m.config.Root, "records") }
func (m *Manager) proofsDir() string            { return filepath.Join(m.config.Root, "proofs") }
func (m *Manager) recordPath(id string) string  { return filepath.Join(m.recordsDir(), id+".json") }
func (m *Manager) receiptPath(id string) string { return filepath.Join(m.proofsDir(), id+".json") }

// RefreshAlertAccess regenerates read-only service authz from canonical active
// records. Local administrative publication uses it when upgrading an old host.
func (m *Manager) RefreshAlertAccess() error {
	return withFileLock(filepath.Join(m.config.Root, ".activation.lock"), m.renderAccessLocked)
}
