package journal

import (
	"strings"
	"testing"

	"filees/internal/domaincatalog"
	"filees/internal/gui/app"
)

func TestCaseCollisionExplainsFailedQueueItemInEveryLanguage(t *testing.T) {
	catalog, err := domaincatalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"pl", "en", "de", "fr", "es"} {
		message, ok := catalog.Message(lang, "sync.case_collision")
		if !ok || message.Text == "" {
			t.Fatal("missing collision guidance", lang)
		}
		vm := app.ViewModel{
			Repos:    []app.RepoViewModel{{ID: "fixture", DisplayName: "CEMPKOWO-HALA"}},
			Activity: []app.ActivityViewModel{{RepoID: "fixture", Path: "02_PROJEKT-BUDOWLANY/CMP_PZT.dwg", Kind: "deleted", Stage: "failed", ErrorID: "collision"}},
			Errors: []app.ErrorViewModel{{ID: "collision", RepoID: "fixture", Code: "SYNC-2028", Severity: "ERROR", Hint: "REQUIRE_ACTION", MessageKey: "sync.case_collision", Message: message.Text,
				Details: "02_PROJEKT-BUDOWLANY/CMP_PZT.dwg / 02_PROJEKT-BUDOWLANY/cmp_pzt.dwg"}},
		}
		rows := Build(vm, testTexts())
		if len(rows) != 1 || !rows[0].Emphasized || !strings.Contains(rows[0].Summary, message.Text) || !strings.Contains(rows[0].Details, "CMP_PZT.dwg") || !strings.Contains(rows[0].Diagnostics, "cmp_pzt.dwg") {
			t.Fatalf("%s: collision hidden or detached from queue: %+v", lang, rows)
		}
	}
}
