package passport

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"filees/pkg/controlclient"
	"filees/pkg/errcat"
)

const StatePending = "pending"

// CheckSettledStore fences disabling edit passports while an intent is unresolved.
// It never deletes the journal or guesses a reservation outcome from policy.
func CheckSettledStore(path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []Passport
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	for _, p := range list {
		if p.State == StatePending || p.State == StateReleasing || p.Pending != nil {
			return errcat.New(errcat.KeyPassportUncertain, nil, nil)
		}
	}
	return nil
}

// CloseRecordedIntents is startup-only, under the WC guard, after a projected
// switch to ordinary editing. It cannot acquire, renew or publish anything.
func (m *Manager) CloseRecordedIntents(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	var failures []error
	for path, p := range m.passports {
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.State != StatePending && p.State != StateReleasing {
			continue
		}
		rel, err := filepath.Rel(m.cfg.WorkingCopy, path)
		if err != nil || !filepath.IsAbs(m.cfg.WorkingCopy) || !filepath.IsLocal(rel) || rel == "." || path != p.Path {
			return errors.New("recorded intent outside the bound working copy")
		}
		if p.State == StateReleasing {
			b, ok := m.backend.(releaseReceiptBackend)
			if !ok || p.FencingToken == "" {
				return errors.New("recorded release backend unavailable")
			}
			_, err = m.releaseRecordedToken(ctx, p, b, true)
		} else {
			err = m.closePendingIntent(ctx, p)
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	if err := errors.Join(failures...); err != nil {
		return err
	}
	return CheckSettledStore(m.storePath)
}

func (m *Manager) closePendingIntent(ctx context.Context, p Passport) error {
	if p.Pending == nil {
		return errcat.New(errcat.KeyPassportUncertain, nil, nil)
	}
	if p.Pending.Stage == "prepare" || p.Pending.Stage == "canceling" {
		_, _, err := m.cancelPendingWithCause(ctx, p, nil)
		return err
	}
	_, _, err := m.finishSettlement(ctx, p, nil)
	return err
}

// PendingStatus carries no token, ticket or client credentials into the GUI.
type PendingStatus struct{ ID, Path, Since, Phase string }

func (m *Manager) publishPendingLocked() {
	if m.cfg.OnPending == nil {
		return
	}
	var pending []PendingStatus
	for _, p := range m.passports {
		if p.State == StateReleasing {
			pending = append(pending, PendingStatus{ID: p.PassportID, Path: p.Path, Since: p.IssuedAt.UTC().Format(time.RFC3339Nano), Phase: "releasing"})
			continue
		}
		if p.State != StatePending || p.Pending == nil {
			continue
		}
		id, since := p.PassportID, p.IssuedAt.UTC().Format(time.RFC3339Nano)
		if ticket := p.Pending.Ticket; ticket != nil {
			id, since = ticket.OperationID, ticket.CreatedAt
		}
		pending = append(pending, PendingStatus{ID: id, Path: p.Pending.Path, Since: since, Phase: p.Pending.Stage})
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].Path < pending[j].Path })
	m.cfg.OnPending(pending)
}

// beginPending and resumePending run under Manager's existing opMu and mu.
func (m *Manager) beginPending(ctx context.Context, path string, meta Metadata, mode string, closeAfter time.Time) (Passport, string, error) {
	i, err := m.backend.(intentBackend).NewLockIntent(path, meta, mode, m.cfg.Now().UTC())
	if err != nil {
		return Passport{}, "", err
	}
	meta = i.Metadata
	p := Passport{Path: path, PassportID: meta.PassportID, InstanceUID: meta.InstanceUID, RealmID: meta.RealmID, IssuedAt: meta.IssuedAt, ExpiresAt: meta.ExpiresAt, HardExpiresAt: meta.HardExpiresAt, CloseAfter: closeAfter, State: StatePending, Pending: &i}
	m.passports[path] = p
	m.publishPendingLocked()
	// On a failed save retain pending in memory. A later retry MUST save again
	// before prepare; it cannot mint a different request or roll back a maybe-write.
	return m.resumePending(ctx, p)
}

func (m *Manager) resumePending(ctx context.Context, p Passport) (Passport, string, error) {
	if m.cfg.BeginMutation != nil {
		if done := m.cfg.BeginMutation(); done != nil {
			defer done()
		}
	}
	b, ok := m.backend.(intentBackend)
	if !ok || p.Pending == nil {
		return p, "", errors.New("passport pending backend unavailable")
	}
	i := *p.Pending
	if err := b.ValidateLockIntent(p.Path, i); err != nil {
		return p, "", err
	}
	if err := ctx.Err(); err != nil {
		return p, "", err
	}
	if i.Stage == "settling" {
		return m.settlePending(ctx, p)
	}
	now := m.cfg.Now().UTC()
	if i.Stage == "canceling" || (i.Stage == "prepare" && (!now.Before(i.Metadata.ExpiresAt) || !now.Before(i.Metadata.HardExpiresAt))) {
		return m.cancelPending(ctx, p)
	}
	checkLive := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := m.cfg.Now().UTC()
		if !now.Before(i.Metadata.ExpiresAt) || !now.Before(i.Metadata.HardExpiresAt) {
			return errcat.New(errcat.KeyPassportUncertain, nil, nil)
		}
		return nil
	}
	if i.Stage != "checking" && !(i.Stage == "locking" && i.Acquisition != nil) {
		if err := checkLive(); err != nil {
			return p, "", err
		}
	}
	var out string
	var acquired *Lock
	var acquisitionStarted time.Time
	if i.Stage == "prepare" {
		if err := m.saveLocked(); err != nil {
			return p, "", err
		}
		if err := b.PrepareLockIntent(ctx, p.Path, i); err != nil {
			if i.Ticket != nil && controlclient.IsAbortedPreparation(err, *i.Ticket) {
				// No acquire was issued in prepare. The server has durably fenced
				// this exact ticket, not guessed the outcome of a later SVN lock.
				return p, "", m.retirePending(p, err)
			}
			if i.Ticket != nil && controlclient.IsRefusedPreparation(err, *i.Ticket) {
				// A bound refusal is not a transient lost reply. Persist the closing
				// direction, settle any execution and cancel the exact preparation
				// before retirement. Never keep replaying it until the new TTL.
				return m.cancelPendingWithCause(ctx, p, err)
			}
			return p, "", err
		}
		// Expiry during control IO must not turn an unsent acquisition into
		// an uncertain locking record. Fence prepare before forgetting it.
		if err := ctx.Err(); err != nil {
			return p, "", err
		}
		if err := checkLive(); err != nil {
			return m.cancelPending(ctx, p)
		}
		i.Stage = "locking"
		p.Pending = &i
		m.passports[p.Path] = p
		m.publishPendingLocked()
		if err := m.saveLocked(); err != nil {
			return p, "", err
		}
		if err := checkLive(); err != nil {
			return p, "", err
		}
		var err error
		acquisitionStarted = time.Now()
		if receipt, ok := b.(acquisitionReceiptBackend); ok {
			acquired, out, err = receipt.AcquireLockIntentReceipt(ctx, p.Path, i)
		} else {
			out, err = b.AcquireLockIntent(ctx, p.Path, i)
		}
		if err != nil {
			return p, out, err
		}
		i.Stage = "checking"
		p.Pending = &i
		m.passports[p.Path] = p
		m.publishPendingLocked()
	}
	// After a restart in locking, never run lock again. Only a WC+server receipt
	// can resolve a lost reply; neither an absent lock nor a copied comment can.
	var lock *Lock
	var err error
	if i.Stage == "checking" {
		// Also retry this save after an earlier storage failure. No new acquire.
		if err := m.saveLocked(); err != nil {
			return p, out, err
		}
		var gone bool
		if acquired != nil && acquisitionReceiptFresh(acquisitionStarted, time.Now()) && ctx.Err() == nil {
			// This exact call received the server token after local WC storage.
			// Saving the completed intent precedes using the one-shot receipt.
			lock = acquired
		} else {
			lock, gone, err = b.ReconcileCompletedLockIntent(ctx, p.Path, i)
		}
		if err == nil && gone {
			return p, out, m.retirePending(p, errcat.New(errcat.KeyPassportStale, nil, nil))
		}
	} else {
		lock, err = b.ConfirmLockIntent(ctx, p.Path, i)
	}
	if err != nil {
		if i.Acquisition != nil {
			return m.settlePending(ctx, p)
		}
		return p, out, err
	}
	if lock == nil || lock.Token == "" {
		if i.Acquisition != nil {
			return m.settlePending(ctx, p)
		}
		return p, out, errcat.New(errcat.KeyPassportUncertain, nil, nil)
	}
	if err := checkLive(); err != nil {
		if i.Acquisition != nil {
			return m.settlePending(ctx, p)
		}
		return p, out, err
	}
	confirmed := p
	confirmed.Pending, confirmed.State, confirmed.FencingToken = nil, StateActive, lock.Token
	confirmed.LastHeartbeatAt = m.cfg.Now().UTC()
	m.passports[p.Path] = confirmed
	if err := m.saveLocked(); err != nil {
		m.passports[p.Path] = p // keep the recovery fence until a successful save
		return p, out, err
	}
	m.publishPendingLocked()
	if m.cfg.Ownership != nil {
		// A restarted pending passport may have had speculative RW removed.
		// Only the durable WC+repository receipt restores it, never a retry.
		if info, err := os.Lstat(p.Path); err == nil && info.Mode().IsRegular() {
			if err := os.Chmod(p.Path, info.Mode().Perm()|0200); err != nil {
				return confirmed, out, err
			}
		}
	}
	return confirmed, out, nil
}

func (m *Manager) retirePending(p Passport, cause error) error {
	delete(m.passports, p.Path)
	if err := m.saveLocked(); err != nil {
		m.passports[p.Path] = p
		return errors.Join(cause, err)
	}
	m.publishPendingLocked()
	return cause
}

func (m *Manager) cancelPending(ctx context.Context, p Passport) (Passport, string, error) {
	return m.cancelPendingWithCause(ctx, p, errcat.New(errcat.KeyPassportAborted, nil, nil))
}

func (m *Manager) cancelPendingWithCause(ctx context.Context, p Passport, cause error) (Passport, string, error) {
	i := *p.Pending
	if i.Stage != "prepare" && i.Stage != "canceling" {
		return p, "", errcat.New(errcat.KeyPassportUncertain, nil, nil)
	}
	i.Stage = "canceling"
	p.Pending = &i
	m.passports[p.Path] = p
	m.publishPendingLocked()
	// Persist this direction even on a later retry after the clock moved back.
	if err := m.saveLocked(); err != nil {
		return p, "", err
	}
	if i.Acquisition != nil {
		closer, ok := m.backend.(interface {
			SettleLockIntent(context.Context, string, LockIntent) error
		})
		if !ok {
			return p, "", errors.New("acquisition recovery unavailable")
		}
		if err := closer.SettleLockIntent(ctx, p.Path, i); err != nil {
			return p, "", err
		}
	}
	if err := m.backend.(intentBackend).CancelLockIntent(ctx, p.Path, i); err != nil {
		return p, "", err
	}
	if err := ctx.Err(); err != nil {
		return p, "", err
	}
	return p, "", m.retirePending(p, cause)
}
