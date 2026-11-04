package commit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	contract "filees/pkg/contract/v1"
	"filees/pkg/runtime"
	"filees/pkg/talk"
)

func TestRecoveryAdmissionSignalWakesOrdinaryPollerAndRearms(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	signals := []chan struct{}{make(chan struct{}), make(chan struct{})}
	waiting := make(chan struct{}, 4)
	finished := make(chan struct{}, 1)
	calls := 0
	c := &projectionCompletionClient{revisionClient: &revisionClient{local: 1, remote: 1}, complete: func() error {
		calls++
		if calls <= len(signals) {
			return fmt.Errorf("wrapped projection: %w", RecoveryAdmissionWait(signals[calls-1]))
		}
		return nil
	}}
	s := &Service{Cli: c, RepoURL: "svn://fixture/repo", Logger: talk.With("admission-test"), OnWorkingCopyRecovery: func(p *contract.WorkingCopyRecoveryStatus) {
		if p == nil {
			finished <- struct{}{}
		} else if p.Phase == "waiting" {
			waiting <- struct{}{}
		}
	}}
	s.Rules.PollInterval = time.Hour // A local hint must not wait for the next network tick.
	s.BindWorkingCopy("repo", wc)
	s.DeferWorkingCopyRecovery()
	<-waiting
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.runPoller(ctx, wc) }()
	defer func() { cancel(); <-done }()
	for _, signal := range signals {
		select {
		case <-waiting:
		case <-ctx.Done():
			t.Fatal("no waiting phase", ctx.Err())
		}
		close(signal)
	}
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("local admission did not wake recovery", ctx.Err())
	}
	cancel()
	<-done
	if calls != 3 || HasPendingWorkingCopyRecovery(wc) || s.workingRecoveryRequired.Load() {
		t.Fatal("recovery did not finish through ordinary fence", calls)
	}
}

func TestRecoveryAdmissionRetryStateCoalescesAndDropsStaleSignals(t *testing.T) {
	var r recoveryRetryState
	first, second := make(chan struct{}), make(chan struct{})
	_, changed := r.snapshot()
	err := errors.Join(errors.New("native diagnostic"), fmt.Errorf("callback: %w", RecoveryAdmissionWait(first)))
	if !IsWorkingCopyRecoveryWaiting(err) {
		t.Fatal("lost waiting classification")
	}
	r.record(err)
	select {
	case <-changed:
	default:
		t.Fatal("sleeping poller not notified")
	}
	got, changed := r.snapshot()
	r.record(err)
	select {
	case <-changed:
		t.Fatal("same hint caused wake storm")
	default:
	}
	if got != first {
		t.Fatal("wrapped hint lost")
	}
	r.record(RecoveryAdmissionWait(second))
	if r.consume(first) || !r.consume(second) || r.consume(second) {
		t.Fatal("stale or repeated wake accepted")
	}
	r.record(RecoveryAdmissionWait(first))
	r.record(nil)
	if r.consume(first) {
		t.Fatal("successful recovery retained old hint")
	}
}

func TestRecoveryAdmissionNotificationDoesNotBypassPause(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	pause := &runtime.SyncPause{}
	pause.SetManual(true)
	c := &revisionClient{local: 1, remote: 1}
	s := &Service{Cli: c, Pause: pause, RepoURL: "svn://fixture/repo", Logger: talk.With("admission-pause")}
	s.Rules.PollInterval = time.Hour
	s.BindWorkingCopy("repo", wc)
	s.DeferWorkingCopyRecovery()
	signal := make(chan struct{})
	close(signal)
	s.recoveryRetry.record(RecoveryAdmissionWait(signal))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.runPoller(ctx, wc) }()
	// Wait only for scheduling consumption, not an inferred completion.
	until := time.Now().Add(time.Second)
	for {
		got, _ := s.recoveryRetry.snapshot()
		if got == nil {
			break
		}
		if time.Now().After(until) {
			cancel()
			<-done
			t.Fatal("wake not consumed")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if c.cleanupCalls != 0 || !s.workingRecoveryRequired.Load() {
		t.Fatal("hint crossed pause or cleared fence")
	}
}

func TestRecoveryAdmissionWithoutFenceDoesNotStartRecovery(t *testing.T) {
	wc := t.TempDir()
	calls := 0
	c := &projectionCompletionClient{revisionClient: &revisionClient{local: 1, remote: 1}, complete: func() error { calls++; return nil }}
	s := &Service{Cli: c, RepoURL: "svn://fixture/repo", Logger: talk.With("admission-stale")}
	s.Rules.PollInterval = time.Hour
	s.BindWorkingCopy("repo", wc)
	signal := make(chan struct{})
	close(signal)
	s.recoveryRetry.record(RecoveryAdmissionWait(signal))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.runPoller(ctx, wc) }()
	until := time.Now().Add(time.Second)
	for {
		got, _ := s.recoveryRetry.snapshot()
		if got == nil {
			break
		}
		if time.Now().After(until) {
			cancel()
			<-done
			t.Fatal("wake not consumed")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if calls != 0 || c.cleanupCalls != 0 || HasPendingWorkingCopyRecovery(wc) {
		t.Fatal("stale hint manufactured recovery", calls)
	}
}
