package client

import (
	"fmt"
	"sort"
)

// These observations are not authority to remove or publish any local file.
// Paths originate from the bound projection, never from a GUI request.
const (
	ProjectionRemoteDeleted = "remote_deleted"
	ProjectionRemoteChanged = "remote_changed"
	ProjectionUnverified    = "unverified"
	ProjectionOrdinary      = "ordinary_file"
	ProjectionUnlistedLocal = "unlisted_local_file"
)

type ProjectionConflict struct {
	Path   string
	Reason string
}

// ProjectionConflictError distinguishes a retained-file decision from an I/O
// failure. Callers must retain the recovery fence, even with no queued uploads.
type ProjectionConflictError struct {
	Revision int64
	Files    []ProjectionConflict
}

func (e *ProjectionConflictError) Error() string {
	return fmt.Sprintf("local reconciliation needs a decision for %d retained files; no files removed or published", len(e.Files))
}

func NewProjectionConflict(revision int64, files []ProjectionConflict) *ProjectionConflictError {
	copy := append([]ProjectionConflict(nil), files...)
	sort.Slice(copy, func(i, j int) bool { return copy[i].Path < copy[j].Path })
	return &ProjectionConflictError{Revision: revision, Files: copy}
}
