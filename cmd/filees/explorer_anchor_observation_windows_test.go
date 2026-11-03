//go:build windows && !nocfapi

package main

import (
	"context"
	"errors"
	"filees/pkg/client"
	"filees/pkg/commit"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

type observationTreeReader struct {
	client.Client
	heads, lists int
	failure      error
}

func (r *observationTreeReader) Revision(context.Context, string) (int64, error) {
	r.heads++
	return 7, nil
}
func (r *observationTreeReader) HistoryListTree(_ context.Context, _ string, rev int64, out string) (client.HistoryTreeSummary, error) {
	r.lists++
	if r.failure != nil {
		return client.HistoryTreeSummary{}, r.failure
	}
	return client.HistoryTreeSummary{Revision: rev}, os.WriteFile(out, []byte("{\"path\":\"x\",\"kind\":\"file\",\"size\":1}\n"), 0600)
}

func TestAnchorObservedTreeCacheAndInvalidation(t *testing.T) {
	for _, mode := range []string{"unchanged", "directory", "pinned", "changed", "offline", "unknown", "empty", "legacy", "seed", "hints", "regressed", "admission", "failure", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			point := filepath.Join(base, "point")
			if e := os.MkdirAll(filepath.Join(point, ".filees"), 0700); e != nil {
				t.Fatal(e)
			}
			store, e := localrepo.Open(filepath.Join(base, "lifecycle.json"))
			if e != nil {
				t.Fatal(e)
			}
			record, e := store.BeginAnchorAttach("s", "r", point, false)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = store.ApproveAttach(record.OperationID, "s", "r", "svn+ssh://host/repo", "rw"); e != nil {
				t.Fatal(e)
			}
			record, e = store.MarkAttached(record.OperationID, "r")
			if e != nil {
				t.Fatal(e)
			}
			ipc := ipcserver.New("unused")
			rs := ipc.RegisterRepoAccess("r", record.RepoURL, point, "s", "rw")
			rs.SetConnectivity(contract.ConnOnline)
			if mode != "unknown" {
				rs.SetObservedHeadRevision(7)
			}
			reader := &observationTreeReader{}
			m := &anchorManager{lifecycle: store, repos: ipc.RepoState, newSVN: func(string) (client.Client, error) { return reader, nil }}
			root, leave, e := m.lockAnchorTreeRefresh(record)
			if e != nil {
				t.Fatal(e)
			}
			leave()
			identity, _ := anchorRemoteIdentity("x", 7, 1)
			old := anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: record.OperationID, URL: record.RepoURL, Root: root, Revision: 7, Nodes: []anchorRemoteNode{{client.HistoryTreeNode{Path: "x", Kind: "file", Size: 1}, identity}}}
			switch mode {
			case "directory":
				id, _ := anchorRemoteIdentity("dir", 7, 0)
				old.Nodes = append(old.Nodes, anchorRemoteNode{client.HistoryTreeNode{Path: "dir", Kind: "dir", Size: -1}, id})
			case "pinned":
				old.Nodes[0].Identity, _ = anchorRemoteIdentity("x", 6, 1)
			case "changed", "admission", "failure":
				rs.SetObservedHeadRevision(8)
			case "regressed":
				rs.SetObservedHeadRevision(6)
			case "offline":
				rs.SetConnectivity(contract.ConnOffline)
			case "empty":
				rs.SetObservedHeadRevision(0)
				old.Revision = 0
				old.Nodes = nil
			case "legacy":
				old.Nodes[0].Identity = "x"
			case "replaced":
				old.Root.Index++
			}
			if mode == "admission" {
				reader.failure = errors.Join(client.ErrNativeAdmissionDeferred, context.DeadlineExceeded)
			}
			if mode == "failure" {
				reader.failure = errors.New("actual listing refused")
			}
			if e = saveAnchorRemoteTree(record, old); e != nil {
				t.Fatal(e)
			}
			if mode == "seed" {
				if e = os.Remove(anchorTreePath(point)); e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(anchorSeedPath(point), []byte(`{"schema":"filees.anchor-seed/v1","revision":7}`), 0600); e != nil {
					t.Fatal(e)
				}
			}
			if mode == "hints" {
				hints := old
				hints.Projection = "pending"
				if e = saveAnchorRemoteTreeAt(record, hints, anchorReprojectionPath(point)); e != nil {
					t.Fatal(e)
				}
			}
			before, _ := os.ReadFile(anchorTreePath(point))
			beforeInfo, _ := os.Stat(anchorTreePath(point))
			got, target, e := m.readAnchorTreeRefresh(t.Context(), record)
			switch mode {
			case "offline", "unknown":
				if !errors.Is(e, errAnchorTreeObservationPending) {
					t.Fatal(e)
				}
			case "admission":
				if !anchorTreeRefreshBusy(e) || !errors.Is(e, context.DeadlineExceeded) {
					t.Fatal(e)
				}
			case "failure", "regressed", "replaced":
				if e == nil || anchorTreeRefreshBusy(e) {
					t.Fatal("real failure hidden", e)
				}
			default:
				if e != nil {
					t.Fatal(e)
				}
				if mode == "changed" && target.Revision != 8 {
					t.Fatal(target)
				}
			}
			expected := 0
			if mode == "changed" || mode == "legacy" || mode == "admission" || mode == "failure" {
				expected = 1
			}
			if mode == "seed" {
				expected = 2
			}
			if reader.heads != 0 || reader.lists != expected {
				t.Fatal("unexpected network reads", reader.heads, reader.lists, expected)
			}
			if mode == "unchanged" || mode == "empty" || mode == "directory" || mode == "pinned" {
				if !reflect.DeepEqual(got, target) {
					t.Fatal("cache not reused")
				}
				m.setRuntime(record, "ready", "")
				m.setTreeRuntimeError(record, errors.New("previous refresh failed"))
				for range 40 {
					m.refreshRemoteTree(t.Context(), record, nil, &anchorTreeRefresh{})
				}
				after, _ := os.ReadFile(anchorTreePath(point))
				afterInfo, _ := os.Stat(anchorTreePath(point))
				if string(before) != string(after) || !os.SameFile(beforeInfo, afterInfo) || reader.heads != 0 || reader.lists != 0 || m.runtimeOf(anchorKey(record)).Phase != "ready" {
					t.Fatal("cache changed or old error not resolved")
				}
			}
			if mode == "hints" {
				if e != nil || !reflect.DeepEqual(got, target) {
					t.Fatal(e)
				}
				raw, _ := os.ReadFile(anchorReprojectionPath(point))
				if len(raw) == 0 {
					t.Fatal("lost pending reprojection")
				}
				rs.SetLocalStatusFunc(func(context.Context, []string, func([]client.StatusEntry) error) error {
					return commit.ErrLocalStatusBusy
				})
				refresh := &anchorTreeRefresh{}
				m.refreshRemoteTree(t.Context(), record, nil, refresh)
				if refresh.target == nil || len(refresh.changes) != 1 || refresh.cursor != 0 {
					t.Fatal("hints skipped", refresh)
				}
				m.refreshRemoteTree(t.Context(), record, nil, refresh)
				if reader.lists != 0 || refresh.target == nil || refresh.cursor != 0 {
					t.Fatal("busy reprojection relisted or lost cursor")
				}
			}
			if mode == "offline" || mode == "unknown" || mode == "admission" {
				m.setRuntime(record, "ready", "")
				m.setTreeRuntimeError(record, errors.New("existing fault"))
				m.refreshRemoteTree(t.Context(), record, nil, &anchorTreeRefresh{})
				if m.runtimeOf(anchorKey(record)).Phase != "failed" {
					t.Fatal("waiting erased prior failure")
				}
			}
		})
	}
}

func TestAnchorAdmissionIsNotAnExecutionTimeout(t *testing.T) {
	if anchorTreeRefreshBusy(context.DeadlineExceeded) {
		t.Fatal("execution timeout hidden")
	}
	if !anchorTreeRefreshBusy(errors.Join(client.ErrNativeAdmissionDeferred, context.DeadlineExceeded)) {
		t.Fatal("admission shown as failure")
	}
}
