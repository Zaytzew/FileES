package actions_test

import (
	"context"
	"strings"
	"testing"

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
