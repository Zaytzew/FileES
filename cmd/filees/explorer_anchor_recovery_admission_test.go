//go:build !nocfapi

package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filees/pkg/commit"
)

func recoverySignal(t *testing.T, err error) <-chan struct{} {
	t.Helper()
	var wait interface{ RecoveryRetrySignal() <-chan struct{} }
	if !errors.Is(err, commit.ErrLocalStatusBusy) || !errors.As(err, &wait) || wait.RecoveryRetrySignal() == nil {
		t.Fatalf("not a deferred recovery: %v", err)
	}
	return wait.RecoveryRetrySignal()
}

func TestAnchorRecoveryFIFOWithObserverAndUserTurns(t *testing.T) {
	m := &anchorManager{localIntentMu: &sync.Mutex{}}
	observer, err := m.enterObserverIntent()
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.enterRecoveryIntent(t.Context(), "a", t.Context())
	a := recoverySignal(t, err)
	_, err = m.enterRecoveryIntent(t.Context(), "b", t.Context())
	b := recoverySignal(t, err)
	// The callback returns without waiting for intent; its WC writer is free.
	select {
	case <-a:
		t.Fatal("notified while mutex held")
	default:
	}
	observer()
	select {
	case <-a:
	default:
		t.Fatal("head not notified after observer")
	}
	select {
	case <-b:
		t.Fatal("FIFO bypass")
	default:
	}
	// Explicit user work may overtake even a notified recovery; it must rearm.
	move, err := m.enterMoveIntent(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.enterRecoveryIntent(t.Context(), "a", t.Context())
	rearmed := recoverySignal(t, err)
	if rearmed == a {
		t.Fatal("closed notification reused")
	}
	move()
	m.pumpRecoveryAdmission(false)
	select {
	case <-rearmed:
	default:
		t.Fatal("rearmed request lost")
	}
	leave, err := m.enterRecoveryIntent(t.Context(), "a", t.Context())
	if err != nil {
		t.Fatal(err)
	}
	leave()
	observer, err = m.enterObserverIntent()
	if err != nil {
		t.Fatal("recovery starved observer", err)
	}
	observer()
	select {
	case <-b:
	default:
		t.Fatal("second recovery lost")
	}
	leave, err = m.enterRecoveryIntent(t.Context(), "b", t.Context())
	if err != nil {
		t.Fatal(err)
	}
	leave()
	if len(m.recoveryAdmission.waiters) != 0 {
		t.Fatal("ticket leak")
	}
}

func TestAnchorRecoveryCancellationExpiryAndBound(t *testing.T) {
	m := &anchorManager{localIntentMu: &sync.Mutex{}}
	m.localIntentMu.Lock()
	provider, stop := context.WithCancel(t.Context())
	callback, cancel := context.WithCancel(t.Context())
	_, err := m.enterRecoveryIntent(callback, "old", provider)
	signal := recoverySignal(t, err)
	cancel()
	m.recoveryAdmission.prune(time.Now())
	if len(m.recoveryAdmission.waiters) != 1 {
		t.Fatal("short callback erased provider's ticket")
	}
	stop()
	m.recoveryAdmission.prune(time.Now())
	if len(m.recoveryAdmission.waiters) != 0 {
		t.Fatal("disconnected provider leaked ticket")
	}
	select {
	case <-signal:
		t.Fatal("disconnect produced an affirmative retry notification")
	default:
	}
	for i := 0; i < anchorRecoveryQueueLimit; i++ {
		_, err = m.enterRecoveryIntent(t.Context(), fmt.Sprint(i), t.Context())
		recoverySignal(t, err)
	}
	_, err = m.enterRecoveryIntent(t.Context(), "overflow", t.Context())
	if !errors.Is(err, commit.ErrLocalStatusBusy) || len(m.recoveryAdmission.waiters) != anchorRecoveryQueueLimit {
		t.Fatal("unbounded admission", err)
	}
	m.localIntentMu.Unlock()
	m.pumpRecoveryAdmission(false)
	m.recoveryAdmission.prune(time.Now().Add(anchorRecoveryNotificationGrace))
	if len(m.recoveryAdmission.waiters) != anchorRecoveryQueueLimit-1 {
		t.Fatal("abandoned notification blocked queue")
	}
}

func TestAnchorRecoverySeveralWCsAndObserverMakeProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m := &anchorManager{localIntentMu: &sync.Mutex{}}
	var background atomic.Int32
	var wg sync.WaitGroup
	initial, err := m.enterObserverIntent()
	if err != nil {
		t.Fatal(err)
	}
	wg.Go(func() {
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if leave, err := m.enterObserverIntent(); err == nil {
					background.Add(1)
					leave()
				}
				m.pumpRecoveryAdmission(true)
			}
		}
	})
	completed := make(chan string, 3)
	for _, key := range []string{"a", "b", "c"} {
		wg.Go(func() {
			for i := 0; i < 12; i++ {
				for {
					leave, err := m.enterRecoveryIntent(ctx, key, ctx)
					if err == nil {
						time.Sleep(time.Millisecond) // keep all three WC writers contending
						leave()
						break
					}
					if ctx.Err() != nil {
						return
					}
					signal := recoverySignal(t, err)
					select {
					case <-signal:
					case <-ctx.Done():
						return
					}
				}
			}
			completed <- key
		})
	}
	for {
		m.recoveryAdmission.mu.Lock()
		queued := len(m.recoveryAdmission.waiters)
		m.recoveryAdmission.mu.Unlock()
		if queued == 3 {
			break
		}
		if ctx.Err() != nil {
			initial()
			cancel()
			wg.Wait()
			t.Fatal("workers did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	initial()
	for range 3 {
		select {
		case <-completed:
		case <-ctx.Done():
			t.Error("recovery starved", ctx.Err())
		}
	}
	cancel()
	wg.Wait()
	if background.Load() == 0 {
		t.Fatal("observer starved")
	}
}
