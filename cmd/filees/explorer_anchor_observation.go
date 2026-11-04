//go:build !nocfapi

package main

import (
	"context"
	"errors"
	"os"

	"filees/pkg/commit"
	"filees/pkg/localrepo"
)

type anchorObservation struct {
	root     os.FileInfo
	rootID   string
	provider context.Context
	bridge   *anchorBridge
}

// Capture/revalidate under brief admission; root handles live only through
// this section or the final writer/ACK. A slow metadata reader holds neither
// intent nor deny-rename handles. Its result is not mutation authority.
func (m *anchorManager) lockObservation(record localrepo.Record, bridge *anchorBridge, prior *anchorObservation) (anchorObservation, func(), error) {
	var current anchorObservation
	leave, err := m.enterObserverIntent()
	if err != nil {
		return current, nil, err
	}
	fail := func(err error) (anchorObservation, func(), error) { leave(); return current, nil, err }
	if err := m.anchorFetchAuthority(record); err != nil {
		return fail(err)
	}
	if commit.HasPendingLocalMutation(record.LocalPath) {
		return fail(commit.LocalMutationPendingError(record.LocalPath))
	}
	rootID, closeRoot, err := guardAnchorObservationRoot(record)
	current.rootID = rootID
	if err != nil {
		return fail(err)
	}
	unlock := func() { closeRoot(); leave() }
	current.root, err = os.Lstat(record.LocalPath)
	if err != nil || !current.root.IsDir() || current.root.Mode()&os.ModeSymlink != 0 {
		unlock()
		return current, nil, errors.New("local observation root unavailable")
	}
	if m.lifecycle != nil {
		m.mu.Lock()
		connection := m.running[anchorKey(record)]
		m.mu.Unlock()
		current.provider, current.bridge = connection.providerCtx, connection.bridge
		if current.provider == nil || current.provider.Err() != nil || current.bridge != bridge ||
			connection.root != record.LocalPath || connection.repoURL != record.RepoURL {
			unlock()
			return current, nil, commit.ErrLocalStatusBusy
		}
	}
	if prior != nil && (!os.SameFile(prior.root, current.root) || prior.rootID != current.rootID ||
		prior.provider != current.provider || prior.bridge != current.bridge) {
		unlock()
		return current, nil, errors.New("local observation attachment changed")
	}
	return current, unlock, nil
}

func (m *anchorManager) readLocalStateBatch(ctx context.Context, record localrepo.Record, bridge *anchorBridge, cursor *string, probe func([]string) ([]cfapiAnswer, error)) (anchorObservation, map[string]cfapiAnswer, []string, error) {
	snapshot, leave, err := m.lockObservation(record, bridge, nil)
	if err != nil {
		return snapshot, nil, nil, err
	}
	leave()
	candidates, paths, err := anchorLocalStateBatch(ctx, record.LocalPath, cursor, probe)
	return snapshot, candidates, paths, err
}
