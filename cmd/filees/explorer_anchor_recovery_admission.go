//go:build !nocfapi

package main

import (
	"context"
	"sync"
	"time"

	"filees/pkg/commit"
)

// FIFO scheduling only. No mutex is reserved while a service is asleep and no
// callback waits under the service writer. Abandoned notifications expire so a
// paused/stopped WC cannot hold up every other point. This is NOT a data lease.
type anchorRecoveryAdmission struct {
	mu           sync.Mutex
	waiters      []*anchorRecoveryTicket
	observerTurn bool
}

type anchorRecoveryTicket struct {
	key      string
	lifetime context.Context
	ready    chan struct{}
	notified time.Time
}

const anchorRecoveryNotificationGrace = 5 * time.Second
const anchorRecoveryQueueLimit = 256

func (q *anchorRecoveryAdmission) prune(now time.Time) {
	kept := q.waiters[:0]
	for _, t := range q.waiters {
		if t.lifetime.Err() != nil || (!t.notified.IsZero() && now.Sub(t.notified) >= anchorRecoveryNotificationGrace) {
			// No positive wake for a disconnected provider. The service's own
			// context/ordinary tick handles cancellation or the new connection.
			continue
		}
		kept = append(kept, t)
	}
	clear(q.waiters[len(kept):])
	q.waiters = kept
}

// The callback context is short-lived; queue lifetime is the connected
// provider, not that callback. A new provider/root gets a distinct ticket.
func (m *anchorManager) enterRecoveryIntent(ctx context.Context, key string, lifetime context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if lifetime == nil {
		lifetime = ctx
	}
	if err := lifetime.Err(); err != nil {
		return nil, err
	}
	if m.localIntentMu == nil {
		return func() {}, nil
	}
	q := &m.recoveryAdmission
	q.mu.Lock()
	defer q.mu.Unlock()
	q.prune(time.Now())
	index := -1
	for i, t := range q.waiters {
		if t.key == key && t.lifetime == lifetime {
			index = i
			break
		}
	}
	if !q.observerTurn && (len(q.waiters) == 0 || index == 0) && !m.observerMustYield() && m.localIntentMu.TryLock() {
		if ctx.Err() != nil || lifetime.Err() != nil || m.observerMustYield() {
			m.localIntentMu.Unlock()
		} else {
			if index == 0 {
				t := q.waiters[0]
				if t.notified.IsZero() {
					close(t.ready)
				}
				q.waiters[0] = nil
				q.waiters = q.waiters[1:]
			}
			return func() {
				q.mu.Lock()
				q.observerTurn = len(q.waiters) > 0
				q.mu.Unlock()
				m.localIntentMu.Unlock()
			}, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if index < 0 {
		if len(q.waiters) >= anchorRecoveryQueueLimit {
			return nil, commit.ErrLocalStatusBusy
		}
		q.waiters = append(q.waiters, &anchorRecoveryTicket{key: key, lifetime: lifetime, ready: make(chan struct{})})
		index = len(q.waiters) - 1
	}
	t := q.waiters[index]
	if !t.notified.IsZero() {
		// Lost to an explicit action after notification: rearm, never spin on
		// a closed channel and never move behind newer recovery requests.
		t.ready, t.notified = make(chan struct{}), time.Time{}
	}
	return nil, commit.RecoveryAdmissionWait(t.ready)
}

func (m *anchorManager) pumpRecoveryAdmission(idleTurn bool) {
	if m.localIntentMu == nil {
		return
	}
	q := &m.recoveryAdmission
	q.mu.Lock()
	defer q.mu.Unlock()
	q.prune(time.Now())
	if idleTurn {
		q.observerTurn = false
	}
	if q.observerTurn || len(q.waiters) == 0 || m.observerMustYield() || !m.localIntentMu.TryLock() {
		return
	}
	m.localIntentMu.Unlock()
	t := q.waiters[0]
	if t.notified.IsZero() {
		t.notified = time.Now()
		close(t.ready)
	}
}

func (m *anchorManager) recoveryObserverAllowed() bool {
	q := &m.recoveryAdmission
	q.mu.Lock()
	defer q.mu.Unlock()
	q.prune(time.Now())
	if len(q.waiters) > 0 && !q.observerTurn {
		return false
	}
	q.observerTurn = false
	return true
}
