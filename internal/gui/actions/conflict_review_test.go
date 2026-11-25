package actions_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"filees/internal/gui/actions"
	"filees/internal/gui/platform"
	"filees/internal/gui/platform/platformtest"
	"filees/internal/gui/tray"
	contract "filees/pkg/contract/v1"
)

type reviewOnlyConflictReader struct{}

func (reviewOnlyConflictReader) ReviewConflicts(context.Context, string) (actions.ConflictReview, error) {
	return actions.ConflictReview{Total: 1, Rows: []actions.ConflictReviewRow{{Path: "cmp_pzt.dwg", Kind: "tree", CaseSibling: "CMP_PZT.dwg"}}}, nil
}

type renameConflictReader struct {
	pending  bool
	received bool
	calls    chan contract.CaseRenameRequest
}

func (f renameConflictReader) ReviewConflicts(context.Context, string) (actions.ConflictReview, error) {
	if f.pending {
		return actions.ConflictReview{CaseRenameAvailable: true, CaseRenamePending: true}, nil
	}
	view, _ := (reviewOnlyConflictReader{}).ReviewConflicts(context.Background(), "")
	view.CaseRenameAvailable = true
	return view, nil
}

func (f renameConflictReader) CaseRename(_ context.Context, _ string, req contract.CaseRenameRequest) (*contract.CaseRenameResult, error) {
	f.calls <- req
	if req.Action == "discover" && f.received {
		return &contract.CaseRenameResult{State: "received", PlanID: "received-plan", Source: req.Path,
			Sibling: "CMP_PZT.dwg", Destination: "already-renamed.dwg", BaseRevision: 3}, nil
	}
	if req.Action == "plan" {
		return &contract.CaseRenameResult{State: "planned", PlanID: "exact-plan", Source: req.Path,
			Sibling: "CMP_PZT.dwg", Destination: req.NewName, BaseRevision: 2}, nil
	}
	return &contract.CaseRenameResult{State: "completed"}, nil
}

func TestCaseRenameConsentAndResume(t *testing.T) {
	for _, mode := range []string{"agree", "inherit", "wrong-extension", "cancel", "resume", "received", "decline-received"} {
		t.Run(mode, func(t *testing.T) {
			pending := mode == "resume"
			received := mode == "received" || mode == "decline-received"
			resolver := renameConflictReader{pending: pending, received: received, calls: make(chan contract.CaseRenameRequest, 3)}
			caps := []string{contract.CapRepoConflictReview, contract.CapRepoCaseRename}
			if received {
				caps = append(caps, contract.CapRepoReceivedCaseRename)
			}
			view := lifecycleView(caps...)
			view.Repos[0].Conflicts = 1
			view.Repos[0].CaseRenamePending = pending
			view.Servers[0].Repos[0] = view.Repos[0]
			dialogs := make(chan platform.ConfirmRequest, 3)
			done := make(chan platform.InfoRequest, 1)
			fake := &platformtest.Fake{
				ConfirmFunc: func(_ context.Context, req platform.ConfirmRequest) (bool, error) {
					dialogs <- req
					return (mode != "cancel" || req.ConfirmText != "Zmień nazwę na serwerze") &&
						(mode != "decline-received" || req.ConfirmText != "Sprawdź i dokończ"), nil
				},
				PromptTextFunc: func(context.Context, platform.PromptTextRequest) (platform.PromptTextResult, error) {
					switch mode {
					case "inherit", "cancel":
						return platform.PromptTextResult{Value: "cmp_pzt-import"}, nil
					case "wrong-extension":
						return platform.PromptTextResult{Value: "cmp_pzt-import.pdf"}, nil
					}
					return platform.PromptTextResult{Value: "cmp_pzt-import.dwg"}, nil
				},
				ShowInfoFunc: func(_ context.Context, req platform.InfoRequest) error { done <- req; return nil },
			}
			intents, cancel := setup(actions.Config{ViewModel: viewCopy(view), ConflictReviewer: resolver, Prompter: fake})
			defer cancel()
			send(t, intents, tray.Intent{Kind: tray.IntentReviewConflicts, ServerID: "office", RepoID: "repo-1"})
			first := awaitCh(t, dialogs, "first confirmation")
			if pending {
				if first.ConfirmText != "Sprawdź i dokończ" {
					t.Fatal(first)
				}
				got := awaitCh(t, resolver.calls, "resume request")
				if got != (contract.CaseRenameRequest{Action: "resume"}) {
					t.Fatal(got)
				}
			} else if received {
				if r := awaitCh(t, resolver.calls, "discover received name"); r.Action != "discover" || r.Path != "cmp_pzt.dwg" {
					t.Fatal(r)
				}
				local := awaitCh(t, dialogs, "confirm local reconciliation")
				if !strings.Contains(local.Text, "cmp_pzt.dwg → already-renamed.dwg") || !strings.Contains(local.Text, "r3") {
					t.Fatal(local)
				}
				if mode == "decline-received" {
					select {
					case r := <-resolver.calls:
						t.Fatalf("declined reconciliation sent %+v", r)
					case <-time.After(50 * time.Millisecond):
					}
					return
				}
				if r := awaitCh(t, resolver.calls, "settle received move"); r != (contract.CaseRenameRequest{Action: "settle_received", PlanID: "received-plan"}) {
					t.Fatal(r)
				}
			} else {
				if first.ConfirmText != "Zachowaj oba pliki" {
					t.Fatal(first)
				}
				if mode == "wrong-extension" {
					msg := awaitCh(t, done, "invalid extension")
					if !strings.Contains(msg.Text, "nie możesz go zmienić") || len(resolver.calls) != 0 || len(dialogs) != 0 {
						t.Fatalf("unexpected response to explicit type change: %+v", msg)
					}
					return
				}
				req := awaitCh(t, resolver.calls, "read-only plan")
				if req.Action != "plan" || req.Path != "cmp_pzt.dwg" || req.NewName != "cmp_pzt-import.dwg" {
					t.Fatal(req)
				}
				last := awaitCh(t, dialogs, "server effect confirmation")
				for _, exact := range []string{"cmp_pzt.dwg → cmp_pzt-import.dwg", "CMP_PZT.dwg", "r2"} {
					if !strings.Contains(last.Text, exact) {
						t.Fatal(last)
					}
				}
				if mode == "cancel" {
					select {
					case p := <-resolver.calls:
						t.Fatalf("cancel sent %+v", p)
					case <-time.After(50 * time.Millisecond):
					}
					return
				}
				got := awaitCh(t, resolver.calls, "approved decision")
				if got != (contract.CaseRenameRequest{Action: "apply", PlanID: "exact-plan"}) {
					t.Fatal(got)
				}
			}
			if result := awaitCh(t, done, "success dialog"); !strings.Contains(result.Text, "Oba pliki") {
				t.Fatal(result)
			}
		})
	}
}

func TestConflictReviewDisplaysBothSpellingsWithoutOfferingMutation(t *testing.T) {
	view := lifecycleView(contract.CapRepoConflictReview)
	view.Repos[0].Conflicts = 1
	view.Servers[0].Repos[0] = view.Repos[0]
	dialogs := make(chan platform.InfoRequest, 1)
	fake := &platformtest.Fake{ShowInfoFunc: func(_ context.Context, r platform.InfoRequest) error { dialogs <- r; return nil }}
	intents, cancel := setup(actions.Config{ViewModel: viewCopy(view), ConflictReviewer: reviewOnlyConflictReader{}, Prompter: fake})
	defer cancel()
	send(t, intents, tray.Intent{Kind: tray.IntentReviewConflicts, ServerID: "office", RepoID: "repo-1"})
	dialog := awaitCh(t, dialogs, "conflict review")
	for _, want := range []string{"cmp_pzt.dwg ↔ CMP_PZT.dwg", "ten sam lokalny plik", "niczego nie zmienia"} {
		if !strings.Contains(dialog.Text, want) {
			t.Fatalf("missing %q in %+v", want, dialog)
		}
	}
}
