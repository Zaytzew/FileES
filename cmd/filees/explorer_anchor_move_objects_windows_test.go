//go:build windows && !nocfapi

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"filees/pkg/client"
	"golang.org/x/sys/windows"
)

func TestTreeMoveProofAndConsentBindObjectsParentsAndBaseline(t *testing.T) {
	r, move := testTreeMoveIntent(t)
	root := anchorReleaseFileID{Volume: 7, Index: 10}
	identity, err := anchorRemoteIdentity(move.Source, move.BaseRevision, 0)
	if err != nil {
		t.Fatal(err)
	}
	proof := anchorMoveObjects{Schema: "filees.anchor-move-objects/v1", Move: move,
		Tree: anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: r.OperationID, URL: r.RepoURL,
			Root: root, Revision: move.BaseRevision, Nodes: []anchorRemoteNode{{HistoryTreeNode: client.HistoryTreeNode{Path: move.Source, Kind: "dir"}, Identity: identity}}},
		Objects: []anchorMoveObject{{Path: move.Source, ID: anchorReleaseFileID{Volume: 7, Index: 11}, Directory: true, RemoteIdentity: identity}}}
	for i, parent := range moveParentPaths(move) {
		id := anchorReleaseFileID{Volume: 7, Index: uint64(20 + i)}
		if parent == "." {
			id = root
		}
		proof.Parents = append(proof.Parents, anchorMoveObject{Path: parent, Directory: true, ID: id})
	}
	if err := validateMoveObjects(&proof, r, root, move); err != nil {
		t.Fatal(err)
	}
	base := testTreeMoveSnapshot(r, move)
	consent, err := treeMoveConsent(&proof, base)
	if err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []string{"object", "parent", "attachment", "revision", "baseline", "scope"} {
		t.Run(mutation, func(t *testing.T) {
			raw, _ := json.Marshal(proof)
			var changed anchorMoveObjects
			if err := json.Unmarshal(raw, &changed); err != nil {
				t.Fatal(err)
			}
			snapshot := testTreeMoveSnapshot(r, move)
			switch mutation {
			case "object":
				changed.Objects[0].ID.Index++
			case "parent":
				changed.Parents[0].ID.Index++
			case "attachment":
				changed.Tree.Operation = "another attachment"
			case "revision":
				changed.Tree.Revision++
			case "baseline":
				snapshot.Entries[0].Size++
			case "scope":
				changed.Move.Destination = "another target"
			}
			got, err := treeMoveConsent(&changed, snapshot)
			if err != nil || got == consent {
				t.Fatal("stale consent accepted", err)
			}
		})
	}
	proof.Parents = proof.Parents[:len(proof.Parents)-1]
	if validateMoveObjects(&proof, r, root, move) == nil {
		t.Fatal("missing parent evidence accepted")
	}
}

func TestTreeMoveParentReplacementRefusesAndRetirementChecksOpenedRecord(t *testing.T) {
	r, _ := testTreeMoveIntent(t)
	parent := filepath.Join(r.LocalPath, "parent")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	guards, err := guardAnchorReleaseDirectories(parent, r.LocalPath)
	if err != nil {
		t.Fatal(err)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(guards[len(guards)-1], &info); err != nil {
		t.Fatal(err)
	}
	closeAnchorReleaseGuards(guards)
	proof := &anchorMoveObjects{Parents: []anchorMoveObject{{Path: "parent", Directory: true, ID: anchorReleaseID(info)}}}
	if err := os.Rename(parent, parent+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	if pins, err := pinMoveParents(r, proof); err == nil {
		closeAnchorReleaseGuards(pins)
		t.Fatal("replacement parent accepted")
	}
	file := filepath.Join(r.LocalPath, "phase.json")
	if err := os.WriteFile(file, []byte(`{"state":"other"}`), 0600); err != nil {
		t.Fatal(err)
	}
	refuse := errors.New("different phase record")
	if err := retireMoveFile(t.Context(), file, func(*os.File) error { return refuse }); !errors.Is(err, refuse) {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("refusal removed record", err)
	}
	if err := retireMoveFile(t.Context(), file, func(*os.File) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("approved record not retired", err)
	}
}

func TestTreeMoveStaleDirectoryIdentityIsBoundButFilesStayExact(t *testing.T) {
	r, move := testTreeMoveIntent(t)
	move.BaseRevision = 49
	root := anchorReleaseFileID{Volume: 7, Index: 10}
	old, _ := anchorRemoteIdentity(move.Source, 48, 0)
	current, _ := anchorRemoteIdentity(move.Source, 49, 0)
	proof := anchorMoveObjects{Schema: "filees.anchor-move-objects/v1", Move: move,
		Tree: anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: r.OperationID, URL: r.RepoURL,
			Root: root, Revision: 49, Nodes: []anchorRemoteNode{{HistoryTreeNode: client.HistoryTreeNode{Path: move.Source, Kind: "dir"}, Identity: current}}},
		Objects: []anchorMoveObject{{Path: move.Source, ID: anchorReleaseFileID{Volume: 7, Index: 11}, Directory: true, RemoteIdentity: old}}}
	for i, parent := range moveParentPaths(move) {
		id := anchorReleaseFileID{Volume: 7, Index: uint64(20 + i)}
		if parent == "." {
			id = root
		}
		proof.Parents = append(proof.Parents, anchorMoveObject{Path: parent, Directory: true, ID: id})
	}
	if err := validateMoveObjects(&proof, r, root, move); err != nil {
		t.Fatal("metadata-only directory's older stamp refused", err)
	}
	for _, mutation := range []string{"future", "path", "bytes", "physical-size", "missing", "kind", "manifest", "malformed", "stale-file"} {
		t.Run(mutation, func(t *testing.T) {
			raw, _ := json.Marshal(proof)
			var changed anchorMoveObjects
			if err := json.Unmarshal(raw, &changed); err != nil {
				t.Fatal(err)
			}
			switch mutation {
			case "future":
				changed.Objects[0].RemoteIdentity, _ = anchorRemoteIdentity(move.Source, 50, 0)
			case "path":
				changed.Objects[0].RemoteIdentity, _ = anchorRemoteIdentity("another", 48, 0)
			case "bytes":
				changed.Objects[0].RemoteIdentity, _ = anchorRemoteIdentity(move.Source, 48, 4096)
			case "physical-size":
				changed.Objects[0].Size = 4096
			case "missing":
				changed.Tree.Nodes = nil
			case "kind":
				changed.Tree.Nodes[0].Kind = "file"
			case "manifest":
				changed.Tree.Nodes[0].Identity, _ = anchorRemoteIdentity("another", 49, 0)
			case "malformed":
				changed.Objects[0].RemoteIdentity = "filees.remote/v1:garbage"
			case "stale-file":
				name := move.Source + "/leaf"
				id, _ := anchorRemoteIdentity(name, 49, 3)
				prior, _ := anchorRemoteIdentity(name, 48, 3)
				changed.Tree.Nodes = append(changed.Tree.Nodes, anchorRemoteNode{HistoryTreeNode: client.HistoryTreeNode{Path: name, Kind: "file", Size: 3}, Identity: id})
				changed.Objects = append(changed.Objects, anchorMoveObject{Path: name, ID: anchorReleaseFileID{Volume: 7, Index: 12}, Size: 3, RemoteIdentity: prior})
			}
			if validateMoveObjects(&changed, r, root, move) == nil {
				t.Fatal("incompatible evidence accepted")
			}
		})
	}
}

func TestTreeMoveLegacyManifestBindsCanonicalDirectoryToItsRevision(t *testing.T) {
	r, move := testTreeMoveIntent(t)
	move.BaseRevision = 49
	root := anchorReleaseFileID{Volume: 7, Index: 10}
	current, _ := anchorRemoteIdentity(move.Source, 49, 0)
	proof := anchorMoveObjects{Schema: "filees.anchor-move-objects/v1", Move: move,
		Tree: anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: r.OperationID, URL: r.RepoURL,
			Root: root, Revision: 49, Nodes: []anchorRemoteNode{{HistoryTreeNode: client.HistoryTreeNode{Path: move.Source, Kind: "dir", Size: -1}, Identity: move.Source}}},
		Objects: []anchorMoveObject{{Path: move.Source, ID: anchorReleaseFileID{Volume: 7, Index: 11}, Directory: true, RemoteIdentity: current}}}
	for i, parent := range moveParentPaths(move) {
		id := anchorReleaseFileID{Volume: 7, Index: uint64(20 + i)}
		if parent == "." {
			id = root
		}
		proof.Parents = append(proof.Parents, anchorMoveObject{Path: parent, Directory: true, ID: id})
	}
	before, err := moveObjectsDigest(&proof)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateMoveObjects(&proof, r, root, move); err != nil {
		t.Fatal("canonical directory refused against its bound legacy manifest", err)
	}
	after, _ := moveObjectsDigest(&proof)
	if before != after || proof.Objects[0].RemoteIdentity != current || proof.Tree.Nodes[0].Identity != move.Source {
		t.Fatal("validation rewrote physical identity or persisted evidence")
	}
	t.Run("older-logical-zero-manifest", func(t *testing.T) {
		copy := proof
		copy.Tree.Nodes = append([]anchorRemoteNode(nil), proof.Tree.Nodes...)
		copy.Tree.Nodes[0].Size = 0
		if err := validateMoveObjects(&copy, r, root, move); err != nil {
			t.Fatal("older logical zero directory refused", err)
		}
	})
	for _, mutation := range []string{"binding", "revision", "future", "path", "bytes", "physical-size", "manifest-size", "manifest-negative", "physical-legacy", "malformed", "file-id", "stale-legacy-file"} {
		t.Run(mutation, func(t *testing.T) {
			raw, _ := json.Marshal(proof)
			var changed anchorMoveObjects
			if err := json.Unmarshal(raw, &changed); err != nil {
				t.Fatal(err)
			}
			switch mutation {
			case "binding":
				changed.Tree.Operation = "other-attachment"
			case "revision":
				changed.Tree.Revision = 50
			case "future":
				changed.Objects[0].RemoteIdentity, _ = anchorRemoteIdentity(move.Source, 50, 0)
			case "path":
				changed.Tree.Nodes[0].Identity = "other"
			case "bytes":
				changed.Objects[0].RemoteIdentity, _ = anchorRemoteIdentity(move.Source, 49, 4096)
			case "physical-size":
				changed.Objects[0].Size = 4096
			case "manifest-size":
				changed.Tree.Nodes[0].Size = 4096
			case "manifest-negative":
				changed.Tree.Nodes[0].Size = -2
			case "physical-legacy":
				changed.Objects[0].RemoteIdentity = move.Source
			case "malformed":
				changed.Tree.Nodes[0].Identity = "filees.remote/v1:invalid"
			case "file-id":
				changed.Objects[0].ID.Index = 0
			case "stale-legacy-file":
				name := move.Source + "/leaf"
				id, _ := anchorRemoteIdentity(name, 48, 3)
				changed.Tree.Nodes = append(changed.Tree.Nodes, anchorRemoteNode{HistoryTreeNode: client.HistoryTreeNode{Path: name, Kind: "file", Size: 3}, Identity: name})
				changed.Objects = append(changed.Objects, anchorMoveObject{Path: name, ID: anchorReleaseFileID{Volume: 7, Index: 12}, Size: 3, RemoteIdentity: id})
			}
			if err := validateMoveObjects(&changed, r, root, move); err == nil {
				t.Fatal("unbound or incompatible legacy evidence accepted")
			}
		})
	}
}

func TestTreeMoveLegacyManifestFilesRequireExactPinnedRevisionAndSize(t *testing.T) {
	r, move := testTreeMoveIntent(t)
	move.BaseRevision = 49
	root := anchorReleaseFileID{Volume: 7, Index: 10}
	dir, _ := anchorRemoteIdentity(move.Source, 49, 0)
	name := move.Source + "/leaf"
	file, _ := anchorRemoteIdentity(name, 49, 3)
	proof := anchorMoveObjects{Schema: "filees.anchor-move-objects/v1", Move: move,
		Tree: anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: r.OperationID, URL: r.RepoURL, Root: root, Revision: 49,
			Nodes: []anchorRemoteNode{
				{HistoryTreeNode: client.HistoryTreeNode{Path: move.Source, Kind: "dir", Size: -1}, Identity: move.Source},
				{HistoryTreeNode: client.HistoryTreeNode{Path: name, Kind: "file", Size: 3}, Identity: name}}},
		Objects: []anchorMoveObject{
			{Path: move.Source, ID: anchorReleaseFileID{Volume: 7, Index: 11}, Directory: true, RemoteIdentity: dir},
			{Path: name, ID: anchorReleaseFileID{Volume: 7, Index: 12}, Size: 3, RemoteIdentity: file}}}
	for i, parent := range moveParentPaths(move) {
		id := anchorReleaseFileID{Volume: 7, Index: uint64(20 + i)}
		if parent == "." {
			id = root
		}
		proof.Parents = append(proof.Parents, anchorMoveObject{Path: parent, Directory: true, ID: id})
	}
	before, _ := moveObjectsDigest(&proof)
	if err := validateMoveObjects(&proof, r, root, move); err != nil {
		t.Fatal("exact pinned file refused against bound legacy listing", err)
	}
	after, _ := moveObjectsDigest(&proof)
	if before != after {
		t.Fatal("validation changed physical or manifest evidence")
	}
	for _, mutation := range []string{"stale", "future", "wrong-size", "manifest-size", "canonical-listing-size", "unknown-size", "wrong-path", "physical-legacy", "malformed", "local-byte-count"} {
		t.Run(mutation, func(t *testing.T) {
			raw, _ := json.Marshal(proof)
			var changed anchorMoveObjects
			if err := json.Unmarshal(raw, &changed); err != nil {
				t.Fatal(err)
			}
			switch mutation {
			case "stale":
				changed.Objects[1].RemoteIdentity, _ = anchorRemoteIdentity(name, 48, 3)
			case "future":
				changed.Objects[1].RemoteIdentity, _ = anchorRemoteIdentity(name, 50, 3)
			case "wrong-size":
				changed.Objects[1].Size = 4
				changed.Objects[1].RemoteIdentity, _ = anchorRemoteIdentity(name, 49, 4)
			case "manifest-size":
				changed.Tree.Nodes[1].Size = 4
			case "canonical-listing-size":
				changed.Tree.Nodes[1].Identity = file
				changed.Tree.Nodes[1].Size = 4
			case "unknown-size":
				changed.Tree.Nodes[1].Size = -1
			case "wrong-path":
				changed.Tree.Nodes[1].Identity = "other"
			case "physical-legacy":
				changed.Objects[1].RemoteIdentity = name
			case "malformed":
				changed.Tree.Nodes[1].Identity = "filees.remote/v1:invalid"
			case "local-byte-count":
				changed.Objects[1].Size = 0
			}
			if err := validateMoveObjects(&changed, r, root, move); err == nil {
				t.Fatal("inexact file accepted")
			}
		})
	}
}
