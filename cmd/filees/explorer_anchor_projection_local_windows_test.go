//go:build windows && !nocfapi

package main

import (
	"strings"
	"testing"

	"filees/pkg/client"
	"filees/pkg/commit"
	"filees/pkg/localrepo"
)

func TestAnchorProjectionDifferenceDoesNotInferContentEquality(t *testing.T) {
	local := anchorRemoteNode{HistoryTreeNode: client.HistoryTreeNode{Path: "Camera/a", Kind: "file", Size: 4}}
	if anchorProjectionDifference(local, anchorRemoteNode{}, false) != client.ProjectionRemoteDeleted {
		t.Fatal("missing path not classified")
	}
	remote := local
	remote.Size = 5
	if anchorProjectionDifference(local, remote, true) != client.ProjectionRemoteChanged {
		t.Fatal("changed size not classified")
	}
	remote.Size = 4
	remote.Kind = "dir"
	if anchorProjectionDifference(local, remote, true) != client.ProjectionRemoteChanged {
		t.Fatal("changed kind not classified")
	}
	remote.Kind = "file"
	if anchorProjectionDifference(local, remote, true) != "" {
		t.Fatal("equal size needs later BASE verification")
	}
}

func TestAnchorProjectionLocalRequiresBoundDeliveryAndCompleteState(t *testing.T) {
	record := localrepo.Record{LocalPath: t.TempDir(), RepoURL: "svn+ssh://fixture/repo"}
	id, _ := anchorRemoteIdentity("folder/a", 3, 4)
	node := anchorRemoteNode{HistoryTreeNode: client.HistoryTreeNode{Path: "folder/a", Kind: "file", Size: 4}, Identity: id}
	size := int64(4)
	state := anchorDeleteFileState{cfapiAnswer: cfapiAnswer{OK: true, Placeholder: true, Local: true, InSync: true, Identity: "filees.local/v1", Size: &size, OnDisk: 4, USN: "12", FileID: "1:2"}, sizesKnown: true}
	if err := anchorProjectionLocalProof(record, node, state); err == nil {
		t.Fatal("missing proof accepted")
	}
	proof := commit.AnchorIntegrityRecord{Path: node.Path, URL: record.RepoURL, Identity: id, FileID: state.FileID, Revision: 3, Size: 4, SHA256: strings.Repeat("a", 64)}
	if err := commit.BeginAnchorIntegrity(record.LocalPath, &proof, false); err != nil {
		t.Fatal(err)
	}
	if err := commit.FinishAnchorIntegrity(record.LocalPath, proof, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := anchorProjectionLocalProof(record, node, state); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*anchorDeleteFileState){
		func(s *anchorDeleteFileState) { s.Partial = true }, func(s *anchorDeleteFileState) { s.InSync = false },
		func(s *anchorDeleteFileState) { s.Modified = 1 }, func(s *anchorDeleteFileState) { s.OnDisk = 3 },
		func(s *anchorDeleteFileState) { s.FileID = "1:3" }, func(s *anchorDeleteFileState) { s.sizesKnown = false },
		func(s *anchorDeleteFileState) { s.USN = "012" }, func(s *anchorDeleteFileState) { s.Directory = true },
		func(s *anchorDeleteFileState) { s.Identity = "filees.local/v1:foreign" },
	} {
		s := state
		mutate(&s)
		if err := anchorProjectionLocalProof(record, node, s); err == nil {
			t.Fatal("unsafe state accepted", s)
		}
	}
	other := record
	other.RepoURL += "-foreign"
	if anchorProjectionLocalProof(other, node, state) == nil {
		t.Fatal("foreign repository accepted")
	}
	node.Identity, _ = anchorRemoteIdentity(node.Path, 4, 4)
	if anchorProjectionLocalProof(record, node, state) == nil {
		t.Fatal("unrelated manifest accepted")
	}
}
