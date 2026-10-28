package client

import (
	"errors"
	"fmt"
	"testing"
)

func TestProjectionDecisionCopiesAndSortsObservations(t *testing.T) {
	files := []ProjectionConflict{{Path: "z", Reason: ProjectionUnverified}, {Path: "a", Reason: ProjectionRemoteDeleted}}
	err := NewProjectionConflict(54, files)
	files[0].Path = "mutated"
	var got *ProjectionConflictError
	if !errors.As(fmt.Errorf("projection: %w", err), &got) || got.Revision != 54 || got.Files[0].Path != "a" || got.Files[1].Path != "z" {
		t.Fatal(got)
	}
}
