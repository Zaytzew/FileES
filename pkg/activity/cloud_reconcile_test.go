package activity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCloudReconciliationPresentationSurvivesRestartAndLegacyReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "activity.json")
	j, err := Open(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	entry := Entry{RepoID: "repo", Path: "received.pdf", Kind: Added, Stage: Pending, CloudReconciling: true}
	if err := j.Record(entry); err != nil {
		t.Fatal(err)
	}
	j, err = Open(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	got := j.List()
	if len(got) != 1 || got[0].Stage != Pending || got[0].PresentationStage() != "cloud_reconciling" || got[0].Revision != 0 {
		t.Fatal("lost cloud presentation or invented result", got)
	}
	// Old daemons ignore the optional presentation field and still receive a
	// stage accepted by their unchanged durable-journal validator.
	var legacy struct {
		Schema  string `json:"schema"`
		Entries []struct {
			Stage Stage `json:"stage"`
		} `json:"entries"`
	}
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &legacy) != nil || legacy.Schema != Schema || legacy.Entries[0].Stage != Pending {
		t.Fatal("legacy persistent format changed", legacy, err)
	}
	if err := j.Record(Entry{RepoID: entry.RepoID, Path: entry.Path, Kind: entry.Kind, Stage: Reconciled}); err != nil {
		t.Fatal(err)
	}
	if j.List()[0].CloudReconciling || j.List()[0].PresentationStage() != "reconciled" {
		t.Fatal(j.List())
	}
}

func TestCloudPresentationCannotClaimTerminalResultOrHideOutgoingGroup(t *testing.T) {
	j, err := Open(filepath.Join(t.TempDir(), "activity.json"), 20)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Record(Entry{RepoID: "repo", Path: "file", Kind: Added, Stage: Published, Revision: 7, CloudReconciling: true}); err == nil {
		t.Fatal("cloud presentation accepted a publication receipt")
	}
	entries := []Entry{
		{RepoID: "repo", Path: "cloud-a", Stage: Pending, CloudReconciling: true},
		{RepoID: "repo", Path: "outgoing", Stage: Pending},
		{RepoID: "repo", Path: "cloud-b", Stage: Pending, CloudReconciling: true},
	}
	limited := LimitGroups(entries, 1)
	if len(limited) != 2 || limited[0].Path != "cloud-a" || limited[1].Path != "cloud-b" {
		t.Fatal(limited)
	}
	if got := LimitGroups(entries, 2); len(got) != 3 {
		t.Fatal(got)
	}
}

func TestCompletedReceiptClearsCloudPresentationWithoutReplayingPublication(t *testing.T) {
	j, err := Open(filepath.Join(t.TempDir(), "activity.json"), 20)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC)
	j.now = func() time.Time { return at }
	entry := Entry{RepoID: "repo", Path: "file", Kind: Modified, Stage: Pending, CloudReconciling: true}
	if err := j.Record(entry); err != nil {
		t.Fatal(err)
	}
	entry.Stage, entry.Revision, entry.CloudReconciling = Published, 7, false
	changed, err := j.RepairCompletedPublication(entry, at.Add(time.Second))
	if err != nil || !changed || j.List()[0].CloudReconciling || j.List()[0].PresentationStage() != "published" {
		t.Fatal(changed, err, j.List())
	}
}
