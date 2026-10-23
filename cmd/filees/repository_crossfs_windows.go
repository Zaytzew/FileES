//go:build windows && !nocfapi

package main

import (
	"context"
	"filees/internal/cfmove"
	"filees/internal/wcmove"
	"filees/pkg/localrepo"
)

func openAnchorRelocationMove(ctx context.Context, r localrepo.Record, source, target string) (*wcmove.Move, error) {
	adapter, err := cfmove.New(anchorHelperPath(), r.ServerID+"\x1f"+r.RepoID)
	if err != nil {
		return nil, err
	}
	return wcmove.OpenCloud(ctx, r.RelocationCopyJournal, source, target, adapter)
}

func preflightAnchorRelocationMove(ctx context.Context, r localrepo.Record) error {
	a, err := cfmove.New(anchorHelperPath(), r.ServerID+"\x1f"+r.RepoID)
	if err != nil {
		return err
	}
	return a.Preflight(ctx, r.LocalPath)
}
