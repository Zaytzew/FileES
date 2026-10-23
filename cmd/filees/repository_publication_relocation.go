package main

import (
	"errors"
	"filees/pkg/commit"
	"filees/pkg/config"
	"filees/pkg/localrepo"
)

func publicationRelocationAllowed(r localrepo.Record, root string) bool {
	if !r.RelocationPreserveRecovery || !r.RelocationMoveExisting || r.Anchor || r.Sparse || r.Purpose != "" || r.ConversionID != "" || r.RemoteDeletionObserved {
		return false
	}
	proof, err := commit.PublicationRelocationProof(root, r.LocalPath, r.PendingLocalPath, r.RepoID, r.RepoURL)
	return err == nil && proof != "" && (r.PublicationRelocationProof == "" || (r.PublicationRelocationSource == r.LocalPath && r.PublicationRelocationProof == proof))
}

func (p *daemonProvisioner) bindPublicationRelocation(r localrepo.Record) (localrepo.Record, error) {
	root := r.LocalPath
	if !workingCopyRootPresent(root) {
		root = r.PendingLocalPath
	}
	if !commit.HasUnresolvedCommit(root) {
		if r.PublicationRelocationProof != "" {
			return r, errors.New("publication disappeared after relocation snapshot")
		}
		return r, nil
	}
	if !publicationRelocationAllowed(r, root) {
		return r, errors.New("unfinished publication relocation is not proven")
	}
	proof, err := commit.PublicationRelocationProof(root, r.LocalPath, r.PendingLocalPath, r.RepoID, r.RepoURL)
	if err != nil {
		return r, err
	}
	return p.local.BindRelocationPublication(r, proof)
}

// The private source/proof is never accepted from a WC or IPC. Run before all
// runtime writers, including startup metadata, so partial rebind can resume.
func finishPublicationRelocation(store *localrepo.Store, repo config.Repo) error {
	if store == nil {
		return nil
	}
	r, err := store.CurrentLifecycle(repo.ServerID, repo.ID)
	if err != nil {
		return err
	}
	if r.PublicationRelocationProof == "" {
		return nil
	}
	if r.State != localrepo.StateAttached || r.LocalPath != repo.LocalPath || r.RepoURL != repo.RepoURL || r.Anchor || r.Sparse || r.Purpose != "" || r.RemoteDeletionObserved {
		return errors.New("publication relocation activation does not match runtime")
	}
	if err := validateWorkingCopyIdentity(r.LocalPath, expectedWorkingCopyIdentity(r.ServerID, r.RepoID, r.RepoURL)); err != nil {
		return err
	}
	if err := commit.RebindRelocatedPublication(r.PublicationRelocationSource, r.LocalPath, r.RepoID, r.RepoURL, r.PublicationRelocationProof); err != nil {
		return err
	}
	_, err = store.CompletePublicationRelocation(r)
	return err
}
