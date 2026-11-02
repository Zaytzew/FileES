package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"

	"filees/internal/wcmove"
	"filees/pkg/clientprofile"
	"filees/pkg/localrepo"
	"filees/pkg/talk"
)

func (p *daemonProvisioner) runCrossVolumeMove(ctx context.Context, r localrepo.Record, profile clientprofile.Profile, svn attachmentSVN, target string) {
	log := talk.With("relocation:" + r.OperationID)
	// Once a copy intent exists, failures retain StateRelocating. Restart must
	// not publish a writer against a source which may already be retained.
	m, err := openRelocationMove(ctx, r, r.LocalPath, target)
	if err == nil {
		err = m.Prepare(ctx)
	}
	if err == nil && r.Anchor {
		err = prepareAnchorRelocationBinding(r, m)
	}
	if err != nil {
		log.Errorf("cross-volume transfer retained for retry: %v", err)
		if ctx.Err() == nil {
			_ = p.local.RecordRelocationCopyError(r.OperationID, err)
		}
		return
	}
	if r.Anchor && p.traceAnchorRelocation != nil {
		p.traceAnchorRelocation(ctx, r, "move_after")
	}
	if err = validateWorkingCopyIdentity(target, expectedWorkingCopyIdentity(r.ServerID, r.RepoID, r.RepoURL)); err != nil {
		log.Errorf("cross-volume target identity: %v", err)
		return
	}
	info, err := svn.GetInfo(ctx, target)
	if err != nil || !infoHasURL(info, r.RepoURL) {
		log.Errorf("cross-volume SVN identity not verified: %v", err)
		return
	}
	if r.PublicationRelocationProof != "" && !publicationRelocationAllowed(r, target) {
		log.Errorf("publication changed during copy; both copies and relocation receipt retained")
		return
	}
	updated, err := p.local.CompleteRelocation(r.OperationID)
	if err != nil {
		log.Errorf("persist cross-volume activation: %v", err)
		return
	}
	// CFAPI also waits for verified root rebinding after cleanup. Its copied
	// metadata still names the old volume until that durable step succeeds.
	p.cleanupCrossVolumeMove(ctx, updated)
	p.publishLocalRecord(ctx, updated, profile)
	if p.anchorChanged != nil {
		p.anchorChanged()
	}
}

func (p *daemonProvisioner) cleanupCrossVolumeMove(ctx context.Context, r localrepo.Record) {
	p.crossMoveCleanupMu.Lock()
	defer p.crossMoveCleanupMu.Unlock()
	var ok bool
	r, ok = p.local.Get(r.OperationID)
	if !ok {
		return
	}
	if r.RelocationCopyJournal == "" || r.State != localrepo.StateAttached || r.RemoteDeletionObserved {
		return
	}
	// The lifecycle owns the private journal; Open revalidates derived paths and
	// the entire stored inventory before permitting deletion of retained files.
	f, err := os.Open(r.RelocationCopyJournal)
	if err != nil {
		talk.With("relocation:"+r.OperationID).Errorf("read transfer cleanup receipt: %v", err)
		return
	}
	var header struct{ Source, Target string }
	err = json.NewDecoder(io.LimitReader(f, 64<<20)).Decode(&header)
	f.Close()
	if err == nil && header.Target != r.LocalPath {
		err = errors.New("cleanup target differs from active lifecycle")
	}
	var m *wcmove.Move
	if err == nil {
		m, err = openRelocationMove(ctx, r, header.Source, header.Target)
	}
	if err == nil {
		if r.Anchor {
			err = prepareAnchorRelocationBinding(r, m)
		}
	}
	if err == nil {
		err = m.Cleanup(ctx)
	}
	if err == nil && r.Anchor {
		err = finishAnchorRelocationBinding(r, m)
	}
	if err == nil {
		_, err = p.local.CompleteRelocationCopyCleanup(r.OperationID, r.RelocationCopyJournal)
	}
	if err != nil {
		talk.With("relocation:"+r.OperationID).Errorf("retained source cleanup pending: %v", err)
		if ctx.Err() == nil {
			_ = p.local.RecordRelocationCopyError(r.OperationID, err)
		}
	}
}

func openRelocationMove(ctx context.Context, r localrepo.Record, source, target string) (*wcmove.Move, error) {
	if r.Anchor {
		return openAnchorRelocationMove(ctx, r, source, target)
	}
	return wcmove.OpenContext(ctx, r.RelocationCopyJournal, source, target)
}
