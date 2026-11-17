package main

import (
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestActionErrorToastClassificationAndHistoricalBaseline(t *testing.T) {
	now := time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		severity, hint string
		want           bool
	}{
		{"ERROR", "REQUIRE_ACTION", true}, {"WARN", "ADMIN_ONLY", true}, {"FATAL", "NONE", true},
		{"INFO", "REQUIRE_ACTION", false}, {"ERROR", "RETRY_BACKOFF", false}, {"ERROR", "RETRY_LOCAL", false},
		{"WARN", "NONE", false}, {"INFO", "NONE", false},
	} {
		t.Run(tc.severity+"/"+tc.hint, func(t *testing.T) {
			p := errorAlertPolicy{now: func() time.Time { return now }}
			base := Snapshot{Connected: true, Errors: []ErrorProjection{{ID: "old", Severity: "ERROR", Hint: "REQUIRE_ACTION", Timestamp: now.Add(-time.Hour).Format(time.RFC3339)}}}
			if got := p.Observe(base); len(got) != 0 {
				t.Fatal("history replay", got)
			}
			s := Snapshot{Connected: true, Repositories: []RepoProjection{{ID: "r", DisplayName: "Twardowska", State: "degraded", Connectivity: "online"}},
				Errors: []ErrorProjection{{ID: "new", RepoID: "r", Code: "SYNC-2025", Severity: tc.severity, Hint: tc.hint, Message: "Sprawdź plik", Timestamp: now.Add(time.Second).Format(time.RFC3339)}}}
			got := p.Observe(s)
			if (len(got) == 1) != tc.want {
				t.Fatal(got)
			}
			if tc.want && (!strings.Contains(got[0].Body, "Twardowska") || !strings.Contains(got[0].Body, "SYNC-2025") || !strings.Contains(got[0].Body, "dziennik")) {
				t.Fatal(got)
			}
			if got := p.Observe(s); len(got) != 0 {
				t.Fatal("tick replay", got)
			}
		})
	}
}

func TestActionErrorToastEpisodeSurvivesReconnectAndRearmsAfterRecovery(t *testing.T) {
	now := time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC)
	p := errorAlertPolicy{now: func() time.Time { return now }}
	base := Snapshot{Connected: true, Repositories: []RepoProjection{{ID: "r", State: "active", Connectivity: "online"}}}
	p.Observe(base)
	problem := func(id string) Snapshot {
		return Snapshot{Connected: true, Repositories: []RepoProjection{{ID: "r", State: "degraded", Connectivity: "online"}}, Errors: []ErrorProjection{{ID: id, RepoID: "r", Code: "SYNC-2025", Severity: "ERROR", Hint: "REQUIRE_ACTION", Timestamp: now.Add(time.Minute).Format(time.RFC3339), Message: "held"}}}
	}
	if got := p.Observe(problem("one")); len(got) != 1 {
		t.Fatal(got)
	}
	if got := p.Observe(problem("two")); len(got) != 0 {
		t.Fatal("same problem/new log ID", got)
	}
	p.Observe(Snapshot{Connected: false})
	p.Observe(Snapshot{Connected: true, Stale: true})
	if got := p.Observe(problem("three")); len(got) != 0 {
		t.Fatal("reconnect replay", got)
	}
	offline := base
	offline.Repositories = []RepoProjection{{ID: "r", State: "active", Connectivity: "offline"}}
	p.Observe(offline)
	if got := p.Observe(problem("four")); len(got) != 0 {
		t.Fatal("unconfirmed active rearmed", got)
	}
	p.Observe(base)
	if got := p.Observe(problem("five")); len(got) != 1 {
		t.Fatal("new episode suppressed", got)
	}
	p.Observe(base)
	if got := p.Observe(problem("five")); len(got) != 0 {
		t.Fatal("old record after recovery replayed", got)
	}
}

func TestActionErrorToastGroupsBurstsAndLocalizesWithoutExposingDiagnostics(t *testing.T) {
	now := time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC)
	language, err := loadNativeLanguage()
	if err != nil {
		t.Fatal(err)
	}
	for _, locale := range []string{"pl", "en", "de", "fr", "es"} {
		language.selectLocale(locale)
		cloud := language.text("journal.stage.cloudReconciling")
		if strings.HasPrefix(cloud, "[") || cloud == language.text("journal.stage.pending") || strings.HasPrefix(language.text("journal.queueCloudReconciling"), "[") {
			t.Fatal("missing/distinct cloud labels", locale, cloud)
		}
		p := errorAlertPolicy{now: func() time.Time { return now }}
		p.Observe(Snapshot{Connected: true})
		s := Snapshot{Connected: true, Repositories: []RepoProjection{{ID: "r", DisplayName: "Żółć {code}", State: "degraded", Connectivity: "online"}}, Errors: []ErrorProjection{
			{ID: "one", RepoID: "r", Code: "ONE", Severity: "ERROR", Hint: "REQUIRE_ACTION", Timestamp: now.Add(time.Second).Format(time.RFC3339)},
			{ID: "two", RepoID: "r", Code: "TWO", Severity: "WARN", Hint: "ADMIN_ONLY", Timestamp: now.Add(time.Second).Format(time.RFC3339)},
		}}
		got := p.Observe(s, language)
		if len(got) != 1 || !strings.Contains(got[0].Body, "2") || !strings.Contains(got[0].Body, "Żółć {code}") || strings.Contains(got[0].Title, "[notification.") {
			t.Fatal(locale, got)
		}
		if replay := p.Observe(s, language); len(replay) != 0 {
			t.Fatal("language/snapshot replay", replay)
		}
	}
	// The live tray dispatches these through the OS notifier, not the
	// action-feedback banner shown only inside the main window.
	raw, err := os.ReadFile("tray_bridge.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "errorAlerts.Observe(snapshot, language)") || !strings.Contains(string(raw), "notifier.Notify(host.Context(), notification)") {
		t.Fatal("missing native notification route")
	}
}

func TestActionErrorToastIgnoresDelayedHistoryAndBoundsText(t *testing.T) {
	now := time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC)
	p := errorAlertPolicy{now: func() time.Time { return now }}
	p.Observe(Snapshot{Connected: true})
	s := Snapshot{Connected: true, Errors: []ErrorProjection{{ID: "delayed", Code: "OLD", Severity: "FATAL", Timestamp: now.Add(-time.Hour).Format(time.RFC3339)}}}
	if got := p.Observe(s); len(got) != 0 {
		t.Fatal("delayed history replay", got)
	}
	s.Errors = []ErrorProjection{{ID: "invalid", Code: "X", Severity: "FATAL", Timestamp: "invalid"}}
	if got := p.Observe(s); len(got) != 0 {
		t.Fatal("unknown age replay", got)
	}
	s.Errors = []ErrorProjection{{ID: "large", Code: "X", Severity: "ERROR", Hint: "REQUIRE_ACTION", Timestamp: now.Add(time.Second).Format(time.RFC3339), Message: strings.Repeat("😀", 1000)}}
	got := p.Observe(s)
	if len(got) != 1 || !utf8.ValidString(got[0].Body) || len([]rune(got[0].Body)) > 250 {
		t.Fatal(got)
	}
}

func TestActionErrorSameJournalIDInTwoRepositoriesIsNotLost(t *testing.T) {
	now := time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC)
	p := errorAlertPolicy{now: func() time.Time { return now }}
	p.Observe(Snapshot{Connected: true})
	s := Snapshot{Connected: true, Repositories: []RepoProjection{{ID: "a", DisplayName: "Alpha"}, {ID: "b", DisplayName: "Beta"}}}
	for _, repo := range []string{"a", "b"} {
		s.Errors = append(s.Errors, ErrorProjection{ID: "same-second:SYNC-2025", RepoID: repo, Code: "SYNC-2025", Severity: "ERROR", Hint: "REQUIRE_ACTION", Timestamp: now.Add(time.Second).Format(time.RFC3339)})
	}
	got := p.Observe(s)
	if len(got) != 1 || !strings.Contains(got[0].Body, "2") || !strings.Contains(got[0].Body, "Alpha") || !strings.Contains(got[0].Body, "Beta") {
		t.Fatal("same ID hid another repository", got)
	}
	if got := p.Observe(s); len(got) != 0 {
		t.Fatal(got)
	}
}
