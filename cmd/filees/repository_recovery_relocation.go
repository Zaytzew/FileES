package main

import (
	"filees/pkg/clientview"
	"filees/pkg/localrepo"
)

// After a crash the old runtime can be absent because the durable relocation
// has already retained its source. Absence alone never proves quiescence:
// require the exact private recovery move and reapply supervisor stop/generation.
func recoveryRelocationResumeAllowed(q provisionedAttachment, view clientview.View, store *localrepo.Store) bool {
	if !q.Quiesce || q.Detach || q.Conversion != nil || q.RecoveryMove == nil || store == nil {
		return false
	}
	r, err := store.CurrentLifecycle(q.Repo.ServerID, q.Repo.ID)
	if err != nil || r != *q.RecoveryMove || !r.RelocationPreserveRecovery || !r.RelocationQueued || !r.RelocationMoveExisting || r.State != localrepo.StateRelocating || r.RemoteDeletionObserved || r.ConversionID != "" || r.PendingLocalPath == "" {
		return false
	}
	matches := 0
	for _, projected := range view.Repositories {
		if projected.RepoID != r.RepoID {
			continue
		}
		matches++
		if projected.State != "active" || projected.URL != r.RepoURL || projected.Access != r.Access || (projected.Access != "r" && projected.Access != "rw") || projected.Purpose != "" {
			return false
		}
	}
	return matches == 1
}
