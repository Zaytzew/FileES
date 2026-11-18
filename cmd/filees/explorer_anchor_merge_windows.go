//go:build windows && !nocfapi

package main

import (
	"errors"
	"filees/pkg/commit"
	"filees/pkg/errcat"
	"filees/pkg/localrepo"
	"golang.org/x/sys/windows"
)

func withAnchorProjectionBoundTree(record localrepo.Record, operation func(commit.AnchorProjectionSnapshot) error) error {
	guards, err := guardAnchorReleaseDirectories(record.LocalPath, record.LocalPath)
	if err != nil {
		return err
	}
	defer closeAnchorReleaseGuards(guards)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(guards[len(guards)-1], &info); err != nil {
		return err
	}
	tree, err := loadAnchorRemoteTree(record, anchorReleaseID(info))
	if err != nil {
		return err
	}
	// A reprojection hint in the canonical slot is not an older tree
	// awaiting refresh: the normal refresh does not clear that marker.
	if tree.Projection != "" {
		return errors.New("received directory canonical map contains a reprojection marker")
	}
	if !anchorTreeCanonical(tree) {
		return errcat.New(errcat.KeyAnchorTreeWaiting, nil, errors.New("received directory requires a complete canonical remote tree"))
	}
	nodes := make(map[string]string, len(tree.Nodes))
	for _, node := range tree.Nodes {
		nodes[node.Path] = node.Kind
	}
	return operation(commit.AnchorProjectionSnapshot{Revision: tree.Revision, Nodes: nodes})
}

// The same strict manifest/root binding as remote refresh and release. It
// supplies the already-known BASE, never a newer HEAD guessed during a copy.
func anchorMergeBoundRevision(record localrepo.Record) (int64, error) {
	guards, err := guardAnchorReleaseDirectories(record.LocalPath, record.LocalPath)
	if err != nil {
		return 0, err
	}
	defer closeAnchorReleaseGuards(guards)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(guards[len(guards)-1], &info); err != nil {
		return 0, err
	}
	tree, err := loadAnchorRemoteTree(record, anchorReleaseID(info))
	return tree.Revision, err
}
