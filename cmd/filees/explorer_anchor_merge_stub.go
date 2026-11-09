//go:build !windows || nocfapi

package main

import (
	"errors"
	"filees/pkg/commit"
	"filees/pkg/localrepo"
)

func withAnchorProjectionBoundTree(localrepo.Record, func(commit.AnchorProjectionSnapshot) error) error {
	return errors.New("received directory reconciliation unavailable on this build")
}

func anchorMergeBoundRevision(localrepo.Record) (int64, error) {
	return 0, errors.New("virtual folder merge unavailable on this build")
}
