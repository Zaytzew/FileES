package actions_test

import (
	"context"
	"testing"

	"filees/internal/gui/actions"
	"filees/internal/gui/app"
	"filees/internal/gui/tray"
	contract "filees/pkg/contract/v1"
)

type repoPauseCall struct {
	server, repo string
	paused       bool
}
type fakeRepoPauser struct {
	fakeShouts
	calls chan repoPauseCall
}

func (f *fakeRepoPauser) RepoPause(_ context.Context, server, repo string, paused bool) error {
	f.calls <- repoPauseCall{server, repo, paused}
	return nil
}

func TestControllerRepoPauseUsesFreshExactIdentityAndRefreshes(t *testing.T) {
	store := &vmStore{}
	store.Store(app.ViewModel{Connected: true, Capabilities: map[string]bool{contract.CapRepoPause: true}, Repos: []app.RepoViewModel{{ID: "r", ServerID: "s", Attached: true, LocalPath: wcPath("/fixture")}}})
	pauser := &fakeRepoPauser{calls: make(chan repoPauseCall, 2)}
	refresh := make(chan struct{}, 2)
	intents, cancel := setup(actions.Config{ViewModel: store.Load, Shouts: pauser, Refresh: func() { refresh <- struct{}{} }})
	defer cancel()
	for _, kind := range []tray.IntentKind{tray.IntentPauseRepository, tray.IntentResumeRepository} {
		send(t, intents, tray.Intent{Kind: kind, RepoID: "r", ServerID: "s"})
		got := awaitCh(t, pauser.calls, "repo pause")
		if got.server != "s" || got.repo != "r" || got.paused != (kind == tray.IntentPauseRepository) {
			t.Fatal(got)
		}
		awaitCh(t, refresh, "refresh after ACK")
	}
	send(t, intents, tray.Intent{Kind: tray.IntentPauseRepository, RepoID: "r", ServerID: "wrong"})
	assertNotReceived(t, pauser.calls, "wrong server")
}
