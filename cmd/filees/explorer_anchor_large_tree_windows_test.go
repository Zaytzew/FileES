//go:build windows && !nocfapi

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filees/pkg/client"
	"filees/pkg/localrepo"
)

func TestLargeAnchorTreeRefreshAndCacheRoundTrip(t *testing.T) {
	point := t.TempDir()
	if err := os.MkdirAll(filepath.Join(point, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	r := localrepo.Record{ServerID: "fixture", RepoID: "repo", OperationID: "operation", RepoURL: "svn+ssh://fixture/repo", LocalPath: point}
	guards, root, err := guardAnchorMoveState(r)
	if err != nil {
		t.Fatal(err)
	}
	closeAnchorReleaseGuards(guards)
	reader := &conversionSeedReader{body: largeSeedListing(20005), summary: client.HistoryTreeSummary{Revision: 521, Files: 20005}}
	m := &anchorManager{newSVN: func(string) (client.Client, error) { return reader, nil }}
	nodes, err := m.readRemoteTree(t.Context(), r, 521, false)
	if err != nil || len(nodes) != 20005 {
		t.Fatalf("refresh: %d %v", len(nodes), err)
	}
	// Longer names exercise both the former 8 MiB path and 20 MiB JSON caps.
	nodes = make([]anchorRemoteNode, 50000)
	for i := range nodes {
		path := fmt.Sprintf("%06d-%s.jpg", i, strings.Repeat("x", 220))
		identity, err := anchorRemoteIdentity(path, 521, 1048576)
		if err != nil {
			t.Fatal(err)
		}
		nodes[i] = anchorRemoteNode{client.HistoryTreeNode{Path: path, Kind: "file", Size: 1048576}, identity}
	}
	if err := validateAnchorRemoteNodes(nodes); err != nil {
		t.Fatal(err)
	}
	tree := anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: r.OperationID, URL: r.RepoURL, Root: root, Revision: 521, Nodes: nodes}
	if err := saveAnchorRemoteTree(r, tree); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(anchorTreePath(point))
	if err != nil || info.Size() <= 20<<20 {
		t.Fatal("fixture did not exceed former JSON budget", err)
	}
	loaded, err := loadAnchorRemoteTree(r, root)
	if err != nil || len(loaded.Nodes) != len(nodes) || loaded.Revision != 521 || loaded.Nodes[49999] != nodes[49999] {
		t.Fatal("large persisted tree not reusable", err)
	}
	r.OperationID = "replacement"
	if _, err := loadAnchorRemoteTree(r, root); err == nil {
		t.Fatal("large cache bypassed operation binding")
	}
	if reader.headReads != 0 {
		t.Fatal("refresh changed bound revision")
	}
}
