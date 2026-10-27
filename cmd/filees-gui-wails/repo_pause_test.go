package main

import (
	"testing"

	guiapp "filees/internal/gui/app"
	"filees/internal/gui/journal"
	"filees/internal/gui/tray"
	contract "filees/pkg/contract/v1"
)

func TestRepoPauseProjectionAndActionsAreIdentityBound(t *testing.T) {
	vm := guiapp.ViewModel{Connected: true, Capabilities: map[string]bool{contract.CapRepoPause: true, contract.CapRepoPublish: true},
		Repos: []guiapp.RepoViewModel{{ID: "r", ServerID: "s", Attached: true, LocalPath: "/fixture", State: contract.StateActive, Access: "rw", SyncPause: contract.RepoPauseStatus{Paused: true, Draining: true}}}}
	row := projectViewModel(vm, journal.Texts{}).Repositories[0]
	if !row.CanPause || !row.SyncPause.Paused || !row.SyncPause.Draining || row.CanPublish {
		t.Fatal(row)
	}
	for _, kind := range []tray.IntentKind{tray.IntentPauseRepository, tray.IntentResumeRepository} {
		intent, ok := translateAction(vm, ActionRequest{Kind: string(kind), RepoID: "r", ServerID: "s"})
		if !ok || intent.RepoID != "r" || intent.ServerID != "s" || intent.Kind != kind {
			t.Fatal(intent, ok)
		}
		if _, ok := translateAction(vm, ActionRequest{Kind: string(kind), RepoID: "r", ServerID: "other"}); ok {
			t.Fatal("wrong server accepted")
		}
	}
	delete(vm.Capabilities, contract.CapRepoPause)
	if projectViewModel(vm, journal.Texts{}).Repositories[0].CanPause {
		t.Fatal("old daemon exposed pause")
	}
}
