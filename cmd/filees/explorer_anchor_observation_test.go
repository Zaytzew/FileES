//go:build !nocfapi

package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
)

func TestAnchorMetadataReadDoesNotHoldIntentOrPinRoot(t *testing.T) {
	for _, mode := range []string{"unchanged", "replace-root", "move-root"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "point")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "one.txt"), []byte("unchanged local bytes"), 0600); err != nil {
				t.Fatal(err)
			}
			m := &anchorManager{localIntentMu: &sync.Mutex{}}
			record := localrepo.Record{LocalPath: root}
			bridge := &anchorBridge{}
			cursor := ""
			called := false
			snapshot, _, paths, err := m.readLocalStateBatch(t.Context(), record, bridge, &cursor, func(paths []string) ([]cfapiAnswer, error) {
				called = true
				leave, err := m.enterMoveIntent(t.Context())
				if err != nil {
					t.Fatal("reader held intent", err)
				}
				defer leave()
				if mode != "unchanged" {
					if err := os.Rename(root, filepath.Join(base, "saved")); err != nil {
						t.Fatal("reader pinned root", err)
					}
					if mode == "replace-root" {
						if err := os.Mkdir(root, 0700); err != nil {
							t.Fatal(err)
						}
					}
				}
				return []cfapiAnswer{{OK: true, USN: "123"}}, nil
			})
			if err != nil || !called || len(paths) != 1 {
				t.Fatal(called, paths, err)
			}
			_, leave, err := m.lockObservation(record, bridge, &snapshot)
			if mode == "unchanged" {
				if err != nil {
					t.Fatal(err)
				}
				leave()
			} else if err == nil {
				leave()
				t.Fatal("stale read authorized effect")
			}
		})
	}
}

func TestAnchorMetadataCursorRollsBackFailedOrCancelledProbe(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "one.txt"), []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	m := &anchorManager{localIntentMu: &sync.Mutex{}}
	for _, probeErr := range []error{os.ErrPermission, os.ErrNotExist, context.Canceled} {
		cursor := ""
		_, _, _, err := m.readLocalStateBatch(t.Context(), localrepo.Record{LocalPath: root}, &anchorBridge{}, &cursor, func([]string) ([]cfapiAnswer, error) { return nil, probeErr })
		if err == nil || cursor != "" {
			t.Fatal(cursor, err)
		}
	}
}

func TestAnchorObservationRejectsChangedProviderAndAttachment(t *testing.T) {
	for _, mode := range []string{"bridge", "provider", "cancel", "detach"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "point")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			store, err := localrepo.Open(filepath.Join(base, "lifecycle.json"))
			if err != nil {
				t.Fatal(err)
			}
			record, err := store.BeginAnchorAttach("server", "repo", root, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = store.ApproveAttach(record.OperationID, "server", "repo", "svn+ssh://host/repo", "rw"); err != nil {
				t.Fatal(err)
			}
			record, err = store.MarkAttached(record.OperationID, "repo")
			if err != nil {
				t.Fatal(err)
			}
			ipc := ipcserver.New("unused")
			ipc.RegisterRepoAccess("repo", record.RepoURL, root, "server", "rw")
			bridge := &anchorBridge{}
			provider, stop := context.WithCancel(t.Context())
			defer stop()
			connection := anchorConnection{root: root, repoURL: record.RepoURL, providerCtx: provider, bridge: bridge}
			m := &anchorManager{localIntentMu: &sync.Mutex{}, lifecycle: store, repos: ipc.RepoState, running: map[string]anchorConnection{anchorKey(record): connection}}
			snapshot, leave, err := m.lockObservation(record, bridge, nil)
			if err != nil {
				t.Fatal(err)
			}
			leave()
			switch mode {
			case "bridge":
				connection.bridge = &anchorBridge{}
			case "provider":
				connection.providerCtx = t.Context()
			case "cancel":
				stop()
			case "detach":
				if _, err := store.BeginDetach("server", "repo", false); err != nil {
					t.Fatal(err)
				}
			}
			m.running[anchorKey(record)] = connection
			_, leave, err = m.lockObservation(record, bridge, &snapshot)
			if err == nil {
				leave()
				t.Fatal("stale provider/attachment authorized effect")
			}
		})
	}
}
