package actions_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"filees/internal/gui/actions"
	"filees/internal/gui/app"
	"filees/internal/gui/platform"
	"filees/internal/gui/platform/platformtest"
	"filees/internal/gui/tray"
)

type blockedPreparationUpdater struct {
	fakeUpdater
	lifecycle *recordingActionLifecycle
	gate      chan struct{}
	entered   chan bool
	planErr   error
	calls     atomic.Int32
}

func (u *blockedPreparationUpdater) UpdatePlan(ctx context.Context) (*actions.UpdatePlan, error) {
	u.calls.Add(1)
	// Observe at entry, not after the slow call has already returned.
	u.entered <- len(u.lifecycle.started) == 1
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-u.gate:
	}
	if u.planErr != nil {
		return nil, u.planErr
	}
	return u.fakeUpdater.UpdatePlan(ctx)
}

func TestUpdatePreparationVisibleBeforePlanAndAlwaysFinished(t *testing.T) {
	for _, outcome := range []string{"confirm", "decline", "plan-error", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			lifecycle := &recordingActionLifecycle{started: make(chan app.PendingAction, 8), finished: make(chan string, 8), awaited: make(chan string, 8)}
			u := &blockedPreparationUpdater{
				fakeUpdater: fakeUpdater{planCalls: make(chan struct{}, 8), applyCalls: make(chan struct{}, 8)},
				lifecycle:   lifecycle, gate: make(chan struct{}), entered: make(chan bool, 8),
			}
			if outcome == "plan-error" {
				u.planErr = errors.New("test plan failure")
			}
			prompter := &platformtest.Fake{ConfirmFunc: func(context.Context, platform.ConfirmRequest) (bool, error) { return outcome == "confirm", nil }}
			intents, cancel := setup(actions.Config{ViewModel: func() app.ViewModel { return app.ViewModel{} }, Updater: u, Prompter: prompter, Notifier: prompter, ActionLifecycle: lifecycle})
			defer cancel()
			send(t, intents, tray.Intent{Kind: tray.IntentUpdateApply})
			select {
			case visible := <-u.entered:
				if !visible {
					t.Fatal("plan started without preparation feedback")
				}
			case <-time.After(time.Second):
				t.Fatal("plan never started")
			}
			preparing := <-lifecycle.started
			if preparing.Kind != "update_apply" || preparing.Label != "Przygotowywanie aktualizacji…" || preparing.ID == "" {
				t.Fatalf("preparation = %+v", preparing)
			}
			// A second click must not launch another preparation/install.
			send(t, intents, tray.Intent{Kind: tray.IntentUpdateApply})
			select {
			case <-u.entered:
				t.Fatal("duplicate plan started")
			case <-time.After(30 * time.Millisecond):
			}
			if outcome == "cancel" {
				cancel()
			} else {
				close(u.gate)
			}
			select {
			case id := <-lifecycle.finished:
				if id != preparing.ID {
					t.Fatalf("finished %q, want %q", id, preparing.ID)
				}
			case <-time.After(time.Second):
				t.Fatal("preparation remains visible")
			}
			if outcome == "confirm" {
				awaitCh(t, u.applyCalls, "confirmed install")
				select {
				case <-lifecycle.finished:
				case <-time.After(time.Second):
					t.Fatal("install remains visible")
				}
			} else {
				assertNotReceived(t, u.applyCalls, "unconfirmed installation")
			}
			if u.calls.Load() != 1 {
				t.Fatalf("plans = %d", u.calls.Load())
			}
		})
	}
}

func TestUpdatePreparationTransitionsThroughDownloadAndInstall(t *testing.T) {
	defer actions.SetUpdateDownloadPoll(actions.SetUpdateDownloadPoll(time.Millisecond))
	lifecycle := &recordingActionLifecycle{started: make(chan app.PendingAction, 8), finished: make(chan string, 8), awaited: make(chan string, 8)}
	updater := &downloadingUpdater{fakeUpdater: fakeUpdater{planCalls: make(chan struct{}, 8), applyCalls: make(chan struct{}, 8)}, pending: 2}
	prompter := &platformtest.Fake{ConfirmFunc: func(context.Context, platform.ConfirmRequest) (bool, error) { return true, nil }}
	intents, cancel := setup(actions.Config{ViewModel: func() app.ViewModel { return app.ViewModel{} }, Updater: updater, Prompter: prompter, Notifier: prompter, ActionLifecycle: lifecycle})
	defer cancel()
	send(t, intents, tray.Intent{Kind: tray.IntentUpdateApply})
	for _, label := range []string{"Przygotowywanie aktualizacji…", "Pobieranie aktualizacji", "Aktualizacja FileES"} {
		var started app.PendingAction
		select {
		case started = <-lifecycle.started:
			if started.Label != label {
				t.Fatalf("label = %q, want %q", started.Label, label)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing stage %q", label)
		}
		select {
		case finished := <-lifecycle.finished:
			if finished != started.ID {
				t.Fatalf("finish %q does not match %q", finished, started.ID)
			}
		case <-time.After(time.Second):
			t.Fatalf("stage %q not finished", label)
		}
	}
	awaitCh(t, updater.applyCalls, "installation after download")
	if len(lifecycle.started) != 0 || len(lifecycle.finished) != 0 {
		t.Fatal("duplicate stage")
	}
}
