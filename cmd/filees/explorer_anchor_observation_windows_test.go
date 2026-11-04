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
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type observationTreeReader struct {
	client.Client
	heads, lists int
	failure      error
	afterList    func()
	count        int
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
	if r.afterList != nil {
		r.afterList()
	}
	if r.count > 0 {
		var data strings.Builder
		for i := 0; i < r.count; i++ {
			fmt.Fprintf(&data, "{\"path\":\"f%03d\",\"kind\":\"file\",\"size\":1}\n", i)
		}
		return client.HistoryTreeSummary{Revision: rev}, os.WriteFile(out, []byte(data.String()), 0600)
	}
	return client.HistoryTreeSummary{Revision: rev}, os.WriteFile(out, []byte("{\"path\":\"x\",\"kind\":\"file\",\"size\":1}\n"), 0600)
}

type treeRefreshAckWriter struct {
	bridge *anchorBridge
	calls  int
	failAt int
}

func (w *treeRefreshAckWriter) Write(data []byte) (int, error) {
	f := strings.Split(strings.TrimSpace(string(data)), "\t")
	w.calls++
	hr := hresultOK
	if w.calls == w.failAt {
		hr = "0x80070005"
	}
	w.bridge.stateMu.Lock()
	if wait, ok := w.bridge.stateWait[f[1]]; ok {
		wait.reply <- hr
	}
	w.bridge.stateMu.Unlock()
	return len(data), nil
}

func TestAnchorTreeRetainsListingAcrossIntentContention(t *testing.T) {
	for _, mode := range []string{"resume", "head-changed", "baseline-changed", "hints-changed", "cancel", "partial-error"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			point := filepath.Join(base, "point")
			if err := os.MkdirAll(filepath.Join(point, ".filees"), 0700); err != nil {
				t.Fatal(err)
			}
			store, err := localrepo.Open(filepath.Join(base, "lifecycle.json"))
			if err != nil {
				t.Fatal(err)
			}
			record, err := store.BeginAnchorAttach("s", "r", point, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = store.ApproveAttach(record.OperationID, "s", "r", "svn+ssh://fixture/repo", "rw"); err != nil {
				t.Fatal(err)
			}
			record, err = store.MarkAttached(record.OperationID, "r")
			if err != nil {
				t.Fatal(err)
			}
			ipc := ipcserver.New("unused")
			rs := ipc.RegisterRepoAccess("r", record.RepoURL, point, "s", "rw")
			rs.SetConnectivity(contract.ConnOnline)
			rs.SetObservedHeadRevision(8)
			intent := &sync.Mutex{}
			reader := &observationTreeReader{count: 130}
			reader.afterList = func() { intent.Lock() }
			m := &anchorManager{lifecycle: store, repos: ipc.RepoState, localIntentMu: intent, newSVN: func(string) (client.Client, error) { return reader, nil }}
			root, leave, err := m.lockAnchorTreeRefresh(record)
			if err != nil {
				t.Fatal(err)
			}
			leave()
			old := anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: record.OperationID, URL: record.RepoURL, Root: root, Revision: 7}
			if err = saveAnchorRemoteTree(record, old); err != nil {
				t.Fatal(err)
			}
			m.setRuntime(record, "ready", "")
			refresh := &anchorTreeRefresh{}
			m.refreshRemoteTree(t.Context(), record, nil, refresh)
			intent.Unlock()
			reader.afterList = nil
			if refresh.target == nil || refresh.target.Revision != 8 || refresh.planned || reader.lists != 1 || m.runtimeOf(anchorKey(record)).Phase != "refreshing" {
				t.Fatal("lost deferred listing", refresh)
			}
			if mode == "head-changed" {
				rs.SetObservedHeadRevision(9)
			}
			if mode == "baseline-changed" {
				old.Revision = 8
				if err = saveAnchorRemoteTree(record, old); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "head-changed" || mode == "baseline-changed" {
				m.refreshRemoteTree(t.Context(), record, nil, refresh)
				if refresh.target != nil || reader.lists != 1 || !refresh.next.IsZero() {
					t.Fatal("stale candidate not discarded")
				}
				return
			}
			if mode == "cancel" {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				m.refreshRemoteTree(ctx, record, nil, refresh)
				if reader.lists != 1 || refresh.target == nil {
					t.Fatal("cancellation lost candidate")
				}
			}
			rs.SetLocalStatusFunc(func(context.Context, []string, func([]client.StatusEntry) error) error {
				return commit.ErrLocalStatusBusy
			})
			m.refreshRemoteTree(t.Context(), record, nil, refresh)
			if reader.lists != 1 || !refresh.planned || refresh.cursor != 0 {
				t.Fatal("writer wait relisted")
			}
			if mode == "hints-changed" {
				hints := old
				hints.Projection = "new-operation:1"
				if err = saveAnchorRemoteTreeAt(record, hints, anchorReprojectionPath(point)); err != nil {
					t.Fatal(err)
				}
			}
			bridge := &anchorBridge{}
			bridge.ready = sync.NewCond(&bridge.queueMu)
			writer := &treeRefreshAckWriter{bridge: bridge}
			if mode == "partial-error" {
				writer.failAt = 2
			}
			done := make(chan struct{})
			go func() { defer close(done); bridge.writeAnswers(writer) }()
			t.Cleanup(func() {
				bridge.queueMu.Lock()
				bridge.closed = true
				bridge.ready.Broadcast()
				bridge.queueMu.Unlock()
				<-done
			})
			rs.SetLocalStatusFunc(func(ctx context.Context, paths []string, confirm func([]client.StatusEntry) error) error {
				return confirm(nil)
			})
			m.refreshRemoteTree(t.Context(), record, bridge, refresh)
			if mode == "hints-changed" {
				if refresh.planned || refresh.cursor != 0 || reader.lists != 1 {
					t.Fatal("new hints were not revalidated before use")
				}
				m.refreshRemoteTree(t.Context(), record, bridge, refresh)
			}
			if mode == "partial-error" {
				stored, e := loadAnchorRemoteTree(record, root)
				if e != nil || stored.Revision != 7 || refresh.target != nil || m.runtimeOf(anchorKey(record)).Phase != "failed" {
					t.Fatal("partial failure acknowledged", e)
				}
				writer.failAt = 0
				refresh.next = time.Time{}
				for range 3 {
					m.refreshRemoteTree(t.Context(), record, bridge, refresh)
				}
				stored, e = loadAnchorRemoteTree(record, root)
				if e != nil || stored.Revision != 8 || reader.lists != 2 || m.runtimeOf(anchorKey(record)).Phase != "ready" {
					t.Fatal("partial error did not safely replay", e)
				}
				return
			}
			if refresh.cursor != 64 || reader.lists != 1 || time.Until(refresh.next) < 0 {
				t.Fatal("first bounded batch", refresh)
			}
			for i := 0; i < 3 && refresh.target != nil; i++ {
				m.refreshRemoteTree(t.Context(), record, bridge, refresh)
			}
			stored, e := loadAnchorRemoteTree(record, root)
			if e != nil || stored.Revision != 8 || len(stored.Nodes) != 130 || reader.lists != 1 || refresh.target != nil || m.runtimeOf(anchorKey(record)).Phase != "ready" {
				t.Fatal("did not finish retained listing", refresh, e)
			}
		})
	}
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
