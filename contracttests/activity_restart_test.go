package contracttests

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"filees/pkg/activity"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcclient"
	"filees/pkg/ipcserver"
)

func TestActivityIPCGroupLimitDoesNotCutCommit(t *testing.T) {
	root := t.TempDir()
	j, err := activity.Open(filepath.Join(root, "activity.json"), 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{2, 5, 22} {
		for i := 0; i < n; i++ {
			if err := j.Record(activity.Entry{RepoID: "repo", Path: fmt.Sprintf("%d/%d", n, i), Kind: activity.Added, Stage: activity.Published, Revision: int64(n)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := j.RecordSession(activity.SessionEvent{ID: "session-test", Phase: "started", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	sock := testSocketPath(t)
	s := ipcserver.New(sock)
	s.SetActivitySource(j)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := ipcclient.New(sock, "test").RepoActivity(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[int64]int{}
	for _, e := range result.Entries {
		counts[e.Revision]++
	}
	for _, n := range []int64{2, 5, 22} {
		if counts[n] != int(n) {
			t.Fatalf("truncated IPC groups: %v", counts)
		}
	}
	result, err = ipcclient.New(sock, "test").RepoActivity(ctx, 1)
	if err != nil || len(result.Entries) != 22 {
		t.Fatalf("single group: %+v, %v", result, err)
	}
	if len(result.Sessions) != 1 || result.Sessions[0].ID != "session-test" || result.Sessions[0].Phase != "started" || result.Sessions[0].At == "" {
		t.Fatalf("session lost in IPC: %+v", result.Sessions)
	}
}

func TestIPCKeepsIncomingReconciledAndPublishedDistinct(t *testing.T) {
	sock := startFakeDaemon(t, func(req contract.Request) contract.Response {
		return contract.OKResponse(req.RequestID, contract.RepoActivityResult{Entries: []contract.ActivityRecord{
			{RepoID: "repo", Path: "incoming", Stage: "received", Revision: 117},
			{RepoID: "repo", Path: "clean", Stage: "reconciled"},
			{RepoID: "repo", Path: "outgoing", Stage: "published", Revision: 118},
		}})
	})
	result, err := ipcclient.New(sock, "test").RepoActivity(context.Background(), 20)
	if err != nil || len(result.Entries) != 3 {
		t.Fatalf("activity=%+v, %v", result, err)
	}
	for i, want := range []string{"received", "reconciled", "published"} {
		if result.Entries[i].Stage != want {
			t.Fatalf("lost activity direction: %+v", result)
		}
	}
	if result.Entries[1].Revision != 0 {
		t.Fatal("reconciliation invented a commit")
	}
}

func TestIPCRestartRequiredSurvivesNewClientConnection(t *testing.T) {
	sock := startFakeDaemon(t, func(req contract.Request) contract.Response {
		return contract.OKResponse(req.RequestID, contract.UpdateStatus{State: "restart_required", CurrentVersion: "967", AvailableVersion: "970", RestartRequired: true})
	})
	for range 2 {
		result, err := ipcclient.New(sock, "test").UpdateStatus(context.Background())
		if err != nil || result.State != "restart_required" || !result.RestartRequired || result.CurrentVersion != "967" {
			t.Fatalf("update=%+v, %v", result, err)
		}
	}
}

func TestCloudActivityUsesExistingWireFieldsWithoutClaimingPublication(t *testing.T) {
	j, err := activity.Open(filepath.Join(t.TempDir(), "activity.json"), 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []activity.Entry{
		{RepoID: "repo", Path: "cloud.pdf", Kind: activity.Added, Stage: activity.Pending, CloudReconciling: true},
		{RepoID: "repo", Path: "local.txt", Kind: activity.Modified, Stage: activity.Pending},
	} {
		if err := j.Record(e); err != nil {
			t.Fatal(err)
		}
	}
	sock := testSocketPath(t)
	s := ipcserver.New(sock)
	s.SetActivitySource(j)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := ipcclient.New(sock, "cloud-presentation-test").RepoActivity(ctx, 20)
	if err != nil || len(result.Entries) != 2 {
		t.Fatal(result, err)
	}
	for _, e := range result.Entries {
		want := "pending"
		if e.Path == "cloud.pdf" {
			want = "cloud_reconciling"
		}
		if e.Stage != want || e.Revision != 0 || e.ErrorID != "" {
			t.Fatal(e)
		}
	}
	// A pre-change result reader has the identical field set. The new label
	// is a string value, not an additional key rejected by strict IPC decoding.
	raw, _ := json.Marshal(result)
	var legacy contract.RepoActivityResult
	if err := contract.DecodeResult(raw, &legacy); err != nil {
		t.Fatal(err)
	}
}
