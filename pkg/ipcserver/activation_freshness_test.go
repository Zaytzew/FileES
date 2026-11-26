package ipcserver

import (
	"encoding/json"
	"testing"

	contract "filees/pkg/contract/v1"
)

func TestIdenticalFreshnessDoesNotInvalidateWholeDesktop(t *testing.T) {
	s := New("")
	events := make(chan contract.Event, 128)
	s.addSub(events)
	defer s.removeSub(events)
	a := contract.ActivationStatus{ServerID: "a", RealmID: "owner", RepositoriesReady: true}
	s.RegisterActivation(a)
	prev := (<-events).Sequence
	check := func(want contract.ActivationStatus) {
		t.Helper()
		select {
		case ev := <-events:
			var got contract.ActivationStatus
			if ev.Sequence != prev+1 || ev.Type != contract.EvActivationChanged || json.Unmarshal(ev.Payload, &got) != nil || got != want {
				t.Fatalf("unexpected activation or sequence: %+v seq=%d after %d", got, ev.Sequence, prev)
			}
			prev = ev.Sequence
		default:
			t.Fatal("actual change was not published")
		}
	}
	quiet := func() {
		t.Helper()
		select {
		case ev := <-events:
			t.Fatalf("duplicate event: %s", ev.Type)
		default:
		}
	}
	for _, change := range []func(*contract.ActivationStatus){
		func(v *contract.ActivationStatus) { v.ServerViewGeneration++ },
		func(v *contract.ActivationStatus) { v.ServerViewProducedAt = "2026-11-26T01:00:00Z" },
		func(v *contract.ActivationStatus) { v.ViewGeneration++ },
		func(v *contract.ActivationStatus) { v.ViewGeneratedAt = v.ServerViewProducedAt },
		func(v *contract.ActivationStatus) { v.ViewSyncedAt = v.ServerViewProducedAt },
		func(v *contract.ActivationStatus) { v.ViewSyncError = "offline" },
		func(v *contract.ActivationStatus) { v.ViewSyncFailures++ },
		func(v *contract.ActivationStatus) { v.Detached = true },
		func(v *contract.ActivationStatus) { v.Detached = false; v.ViewSyncError = ""; v.ViewSyncFailures = 0 },
	} {
		change(&a)
		observation := a
		observation.RealmID = ""
		observation.RepositoriesReady = false // not transport facts
		s.SetActivationFreshness(observation)
		check(a)
		for range 55 {
			s.SetActivationFreshness(observation)
		}
		quiet()
	}
	b := contract.ActivationStatus{ServerID: "b"}
	s.RegisterActivation(b)
	check(b)
	b.ViewGeneration = a.ViewGeneration
	s.SetActivationFreshness(b)
	check(b)
}

func TestFreshnessCannotRestoreStartupRealmRightsOrReadiness(t *testing.T) {
	s := New("")
	s.RegisterActivation(contract.ActivationStatus{ServerID: "lab"})
	current := contract.ActivationStatus{
		ServerID: "lab", DisplayName: "Lab", RealmID: "reader", RealmAlias: "odbiorca",
		ClientID: "client", ClientRole: "normal", CanCreateRepositories: true,
		RepositoriesReady: false, PendingRequiredRepos: 1, SessionTimeoutMin: 45,
	}
	s.RegisterActivation(current)
	observed := contract.ActivationStatus{ServerID: "lab", ViewGeneration: 3,
		ViewSyncedAt: "2026-09-05T13:00:00Z", ViewSyncError: "offline", ViewSyncFailures: 1}
	s.SetActivationFreshness(observed)
	got := s.activations["lab"]
	if got.RealmID != current.RealmID || got.RealmAlias != current.RealmAlias ||
		got.ClientID != current.ClientID || got.DisplayName != current.DisplayName ||
		got.ClientRole != current.ClientRole || !got.CanCreateRepositories ||
		got.RepositoriesReady || got.PendingRequiredRepos != 1 || got.SessionTimeoutMin != 45 {
		t.Fatalf("freshness replaced canonical activation facts: %+v", got)
	}
	if got.ViewGeneration != 3 || got.ViewSyncError != "offline" || got.ViewSyncFailures != 1 {
		t.Fatalf("freshness not applied: %+v", got)
	}
	s.RemoveServer("lab")
	s.SetActivationFreshness(observed)
	if _, exists := s.activations["lab"]; exists {
		t.Fatal("late monitor callback resurrected removed profile")
	}
}
