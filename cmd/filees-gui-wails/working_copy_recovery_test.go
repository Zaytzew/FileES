package main

import (
	contract "filees/pkg/contract/v1"
	"testing"
)

func TestRetainedRecoverySnapshotDoesNotAliasAndMarksStale(t *testing.T) {
	status := &contract.WorkingCopyRecoveryStatus{Phase: "decision_required", Revision: 54, RetainedTotal: 1,
		Retained: []contract.WorkingCopyRetainedFile{{Path: "a.jpg", Reason: "remote_deleted"}}}
	got := currentWorkingCopyRecovery(status, false)
	if got.Phase != "waiting" || len(got.Retained) != 1 {
		t.Fatal(got)
	}
	got.Retained[0].Path = "changed"
	if status.Retained[0].Path != "a.jpg" || status.Phase != "decision_required" {
		t.Fatal("aliased status")
	}
	if currentWorkingCopyRecovery(status, true).Phase != "decision_required" {
		t.Fatal("decision hidden")
	}
}
