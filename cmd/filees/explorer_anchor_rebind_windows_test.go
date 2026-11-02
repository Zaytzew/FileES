//go:build windows && !nocfapi

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"filees/internal/wcmove"
	"filees/pkg/localrepo"
)

func anchorBindingFixture(t *testing.T) (localrepo.Record, *wcmove.Move, anchorReleaseFileID) {
	t.Helper()
	base := t.TempDir()
	source, target := filepath.Join(base, "source"), filepath.Join(base, "target")
	if err := os.MkdirAll(filepath.Join(source, ".filees"), 0700); err != nil {
		t.Fatal(err)
	}
	oldRoot, done, err := anchorBindingRoot(source)
	if err != nil {
		t.Fatal(err)
	}
	done()
	r := localrepo.Record{OperationID: "operation", ServerID: "server", RepoID: "repo", RepoURL: "svn://host/repo", LocalPath: target, Anchor: true, State: localrepo.StateAttached, RelocationCopyJournal: filepath.Join(base, "move.json")}
	tree := anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: r.OperationID, URL: r.RepoURL, Root: oldRoot, Revision: 31}
	for _, name := range anchorMoveBindingNames {
		if name == "anchor-reprojection.json" {
			tree.Projection = "pending-hint"
		}
		raw, _ := json.Marshal(tree)
		if err := os.WriteFile(filepath.Join(source, ".filees", name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(source, "local-document.txt"), []byte("local bytes remain"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := wcmove.Open(r.RelocationCopyJournal, source, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	return r, m, oldRoot
}

func TestAnchorMoveRebindAfterCleanupAndInterruptedReplay(t *testing.T) {
	r, m, oldRoot := anchorBindingFixture(t)
	if err := prepareAnchorRelocationBinding(r, m); err != nil {
		t.Fatal(err)
	}
	root, done, err := anchorBindingRoot(m.Target)
	if err != nil {
		t.Fatal(err)
	}
	done()
	if _, err := loadAnchorRemoteTree(r, root); err == nil {
		t.Fatal("old copy admitted at new root before rebind")
	}
	if _, err := loadAnchorRemoteTree(r, oldRoot); err != nil {
		t.Fatal(err)
	}
	if err := finishAnchorRelocationBinding(r, m); err == nil {
		t.Fatal("changed metadata before mover finished")
	}
	// Prepare's verification remains resumable until cleanup has finished.
	if err := m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := m.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	p, err := readAnchorMoveBinding(r, m)
	if err != nil {
		t.Fatal(err)
	}
	// Crash after only the first metadata replacement.
	tree, err := anchorBindingCurrent(r, p, p.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := saveAnchorRemoteTreeAt(r, tree, filepath.Join(m.Target, ".filees", p.Files[0].Name)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := prepareAnchorRelocationBinding(r, m); err != nil {
			t.Fatal(err)
		}
		if err := finishAnchorRelocationBinding(r, m); err != nil {
			t.Fatal(err)
		}
	}
	got, err := loadAnchorRemoteTree(r, root)
	if err != nil || got.Revision != 31 {
		t.Fatal(got.Revision, err)
	}
	hints, err := loadAnchorRemoteTreeAt(r, root, anchorReprojectionPath(m.Target))
	if err != nil || hints.Projection != "pending-hint" {
		t.Fatal("lost reprojection", err)
	}
	backup, err := readAnchorMoveBinding(r, m)
	if err != nil || !bytes.Equal(backup.Files[0].Before, p.Files[0].Before) {
		t.Fatal("lost before-image", err)
	}
	if raw, err := os.ReadFile(filepath.Join(m.Target, "local-document.txt")); err != nil || string(raw) != "local bytes remain" {
		t.Fatal("changed local document", err)
	}
}

func TestAnchorMoveRebindRefusesUnprovenChanges(t *testing.T) {
	for _, mode := range []string{"changed-before-proof", "changed-after-proof", "wrong-operation", "target-replaced", "missing-proof", "corrupt-proof", "foreign-backup"} {
		t.Run(mode, func(t *testing.T) {
			r, m, _ := anchorBindingFixture(t)
			if mode == "changed-before-proof" {
				_ = os.WriteFile(anchorTreePath(m.Target), []byte("changed"), 0600)
				if err := prepareAnchorRelocationBinding(r, m); err == nil {
					t.Fatal("accepted altered snapshot")
				}
				return
			}
			if mode != "missing-proof" {
				if err := prepareAnchorRelocationBinding(r, m); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.Cleanup(t.Context()); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "changed-after-proof":
				_ = os.WriteFile(anchorReprojectionPath(m.Target), []byte("changed"), 0600)
			case "wrong-operation":
				r.OperationID = "other"
			case "target-replaced":
				if err := os.Rename(m.Target, m.Target+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(m.Target, ".filees"), 0700); err != nil {
					t.Fatal(err)
				}
			case "corrupt-proof":
				_ = os.WriteFile(anchorMoveBindingPath(r), []byte("{}"), 0600)
			case "foreign-backup":
				p, err := readAnchorMoveBinding(r, m)
				if err != nil {
					t.Fatal(err)
				}
				p.Files[0].Before = append(p.Files[0].Before, ' ')
				raw, _ := json.Marshal(p)
				_ = os.WriteFile(anchorMoveBindingPath(r), raw, 0600)
			}
			before, _ := os.ReadFile(anchorTreePath(m.Target))
			if err := finishAnchorRelocationBinding(r, m); err == nil {
				t.Fatal("accepted unproven binding")
			}
			after, _ := os.ReadFile(anchorTreePath(m.Target))
			if !bytes.Equal(before, after) {
				t.Fatal("partial mutation despite failed preflight")
			}
			if mode == "missing-proof" && prepareAnchorRelocationBinding(r, m) == nil {
				t.Fatal("automatic adoption of completed legacy move")
			}
		})
	}
}
