//go:build windows && !nocfapi

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"filees/pkg/client"
	"filees/pkg/commit"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
)

type anchorDelayedTreeReader struct {
	client.Client
	started, proceed chan struct{}
	headUnavailable  bool
	body             string
}

func TestAnchorRefreshBusyBacksOffWithoutLosingEvidence(t *testing.T) {
	m := &anchorManager{localIntentMu: &sync.Mutex{}}
	refresh := &anchorTreeRefresh{}
	m.localIntentMu.Lock()
	defer m.localIntentMu.Unlock()
	for _, delay := range []time.Duration{3, 6, 12, 24, 48, 60, 60} {
		refresh.next = time.Time{}
		m.refreshRemoteTree(t.Context(), localrepo.Record{}, nil, refresh)
		if refresh.readDelay != delay*time.Second || refresh.target != nil || refresh.waitStage != "local-intent-admission" {
			t.Fatal("incorrect waiting evidence", refresh)
		}
		next := refresh.next
		m.refreshRemoteTree(t.Context(), localrepo.Record{}, nil, refresh)
		if next != refresh.next {
			t.Fatal("busy timer bypassed")
		}
	}
}

func TestAnchorRefreshStartupWaitDoesNotReportFailure(t *testing.T) {
	m := &anchorManager{}
	r := localrepo.Record{ServerID: "server", RepoID: "repo"}
	m.setRuntime(r, "ready", "")
	refresh := &anchorTreeRefresh{}
	m.refreshRemoteTree(t.Context(), r, nil, refresh)
	if refresh.readDelay != 3*time.Second || refresh.waitStage != "attachment-admission" || m.runtimeOf(anchorKey(r)).Phase != "ready" {
		t.Fatal("startup admission not classified as waiting", refresh.next, m.runtimeOf(anchorKey(r)))
	}
	if got := m.runtimeOf(anchorKey(r)).Detail; got != "Remote folder refresh: waiting at attachment-admission; revision=-1" {
		t.Fatal("missing passive diagnostic", got)
	}
	m.setTreeRuntimeError(r, errors.New("existing tree failure"))
	before := *m.runtimeOf(anchorKey(r))
	refresh.next = time.Time{}
	m.refreshRemoteTree(t.Context(), r, nil, refresh)
	if *m.runtimeOf(anchorKey(r)) != before {
		t.Fatal("startup wait erased previous evidence")
	}
}

func TestAnchorManifestCacheRequiresExactBytesAndBinding(t *testing.T) {
	dir := t.TempDir()
	r := localrepo.Record{OperationID: "operation", RepoURL: "svn://fixture", LocalPath: dir}
	root := anchorReleaseFileID{Index: 4}
	path := anchorTreePath(dir)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	tree := anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: r.OperationID, URL: r.RepoURL, Root: root, Revision: 1}
	if err := saveAnchorRemoteTree(r, tree); err != nil {
		t.Fatal(err)
	}
	cache := &anchorManifestCache{}
	load := func() (anchorRemoteTree, error) { return readAnchorManifest(r, root, path, cache) }
	if got, err := load(); err != nil || got.Revision != 1 {
		t.Fatal(got, err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	tree.Revision = 2
	if err := saveAnchorRemoteTree(r, tree); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got, err := load(); err != nil || got.Revision != 2 {
		t.Fatal("same-size replacement missed", got, err)
	}
	r.OperationID = "another"
	if _, err := load(); err == nil {
		t.Fatal("wrong operation accepted")
	}
	r.OperationID = tree.Operation
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := load(); err == nil {
		t.Fatal("cache masked malformed receipt")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := load(); !os.IsNotExist(err) {
		t.Fatal("cache masked missing receipt", err)
	}
}

func isolatedLargeManifest(t testing.TB) (localrepo.Record, anchorRemoteTree, string, uint32) {
	t.Helper()
	dir := t.TempDir()
	r := localrepo.Record{OperationID: "fixture", RepoURL: "svn://fixture", LocalPath: dir}
	tree := anchorRemoteTree{Schema: "filees.anchor-tree/v1", Root: anchorReleaseFileID{Index: 3}, Operation: r.OperationID, URL: r.RepoURL, Revision: 1}
	for i := 0; i < 18000; i++ {
		p := fmt.Sprintf("%s-%05d.dwg", strings.Repeat("a", 48), i)
		tree.Nodes = append(tree.Nodes, anchorRemoteNode{HistoryTreeNode: client.HistoryTreeNode{Path: p, Kind: "file", Size: 42}, Identity: p})
	}
	path := anchorTreePath(dir)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveAnchorRemoteTree(r, tree); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() <= anchorSmallManifest || st.Size() > anchorLargeManifest {
		t.Fatal("fixture size", st.Size())
	}
	return r, tree, path, uint32(st.Size())
}

func TestLargeAnchorManifestCache(t *testing.T) {
	r, tree, path, size := isolatedLargeManifest(t)
	pool := &anchorManifestBudget{limit: size}
	first, second := anchorManifestCache{pool: pool}, anchorManifestCache{pool: pool}
	load := func(c *anchorManifestCache) anchorRemoteTree {
		t.Helper()
		v, err := readAnchorManifest(r, tree.Root, path, c)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := load(&first)
	again := load(&first)
	if &v.Nodes[0] != &again.Nodes[0] || pool.used != size {
		t.Fatal("warm validated tree not reused")
	}
	// No space: still decode and validate from disk; don't retain an index.
	cold := load(&second)
	if len(cold.Nodes) != len(v.Nodes) || second.tree.Schema != "" || second.charged != 0 {
		t.Fatal("fallback")
	}
	closeFirst := &anchorDirectoryCursor{cache: &first}
	closeFirst.close()
	closeFirst.close()
	if pool.used != 0 {
		t.Fatal("disconnect leaked capacity")
	}
	load(&second)
	if second.charged != size {
		t.Fatal("released budget not reusable")
	}
	second.index = &anchorDirectoryIndex{}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	tree.Revision++
	if err = saveAnchorRemoteTree(r, tree); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if load(&second).Revision != 2 || second.index != nil {
		t.Fatal("stale tree or directory index after equal-size replacement")
	}
	wrong := tree.Root
	wrong.Index++
	if _, err = readAnchorManifest(r, wrong, path, &second); err == nil || pool.used != 0 {
		t.Fatal("wrong binding or leaked budget")
	}
	load(&second)
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err = readAnchorManifest(r, tree.Root, path, &second); !os.IsNotExist(err) || pool.used != 0 || second.tree.Schema != "" {
		t.Fatal("missing tree hidden or retained")
	}
}

func TestLargeAnchorBudgetConcurrent(t *testing.T) {
	pool := &anchorManifestBudget{limit: 2 * anchorLargeManifest}
	var wg sync.WaitGroup
	caches := make([]anchorManifestCache, 16)
	for i := range caches {
		caches[i].pool = pool
		wg.Add(1)
		go func(c *anchorManifestCache) { defer wg.Done(); c.admit(anchorLargeManifest) }(&caches[i])
	}
	wg.Wait()
	winners := 0
	for i := range caches {
		if caches[i].charged != 0 {
			winners++
		}
	}
	if winners != 2 || pool.used != pool.limit {
		t.Fatal(winners, pool.used)
	}
	for i := range caches {
		if caches[i].admit(anchorLargeManifest + 1) {
			t.Fatal("oversize retained")
		}
		if !caches[i].admit(anchorSmallManifest) {
			t.Fatal("small cache denied")
		}
		caches[i].clear()
	}
	if pool.used != 0 {
		t.Fatal("budget leaked")
	}
}

func BenchmarkLargeAnchorManifest(b *testing.B) {
	r, tree, path, size := isolatedLargeManifest(b)
	for _, mode := range []string{"full", "warm"} {
		b.Run(mode, func(b *testing.B) {
			cache := &anchorManifestCache{}
			if mode == "warm" {
				cache.pool = &anchorManifestBudget{limit: size}
			}
			if _, err := readAnchorManifest(r, tree.Root, path, cache); err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := readAnchorManifest(r, tree.Root, path, cache); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func (r anchorDelayedTreeReader) Revision(context.Context, string) (int64, error) {
	if r.headUnavailable {
		return 0, errors.New("HEAD unavailable")
	}
	return 8, nil
}
func (r anchorDelayedTreeReader) HistoryListTree(_ context.Context, _ string, revision int64, out string) (client.HistoryTreeSummary, error) {
	select {
	case <-r.started:
	default:
		close(r.started)
	}
	<-r.proceed // Simulate even a late result after caller cancellation.
	return client.HistoryTreeSummary{Revision: revision}, os.WriteFile(out, []byte(r.body), 0600)
}

func TestAnchorRefreshNetworkReleasesIntentAndRevalidates(t *testing.T) {
	for _, mode := range []string{"normal", "detach", "move", "root-replaced", "new-manifest", "cancel", "seed", "seed-changed", "fetch-busy", "writer-busy"} {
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
			record, err := store.BeginAnchorAttach("server", "repo", point, false)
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
			ipc.RegisterRepoAccess("repo", record.RepoURL, point, "server", "rw")
			ipc.RepoState("server", "repo").SetObservedHeadRevision(8)
			ipc.RepoState("server", "repo").SetConnectivity(contract.ConnOnline)
			reader := anchorDelayedTreeReader{started: make(chan struct{}), proceed: make(chan struct{}), headUnavailable: mode == "seed" || mode == "seed-changed"}
			busyCalls := 0
			if mode == "fetch-busy" || mode == "writer-busy" {
				reader.body = "{\"path\":\"first.bin\",\"kind\":\"file\",\"size\":4}\n"
				ipc.RepoState("server", "repo").SetLocalStatusFunc(func(context.Context, []string, func([]client.StatusEntry) error) error {
					busyCalls++
					if mode == "writer-busy" {
						return commit.ErrLocalStatusBusy
					}
					return fmt.Errorf("connected provider tree-set refused: 0x800700aa")
				})
			}
			m := &anchorManager{lifecycle: store, repos: ipc.RepoState, localIntentMu: &sync.Mutex{}, newSVN: func(string) (client.Client, error) { return reader, nil }}
			m.setRuntime(record, "ready", "")
			m.setTreeRuntimeError(record, errors.New("previous tree failure"))
			root, leave, err := m.lockAnchorTreeRefresh(record)
			if err != nil {
				t.Fatal(err)
			}
			leave()
			old := anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: record.OperationID, URL: record.RepoURL, Root: root, Revision: 7}
			seed := mode == "seed" || mode == "seed-changed"
			if seed {
				err = os.WriteFile(anchorSeedPath(point), []byte(`{"schema":"filees.anchor-seed/v1","revision":7}`), 0600)
			} else {
				err = saveAnchorRemoteTree(record, old)
			}
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			refresh := &anchorTreeRefresh{}
			go func() { defer close(done); m.refreshRemoteTree(ctx, record, nil, refresh) }()
			select {
			case <-reader.started:
			case <-time.After(5 * time.Second):
				t.Fatal("listing did not start")
			}
			// These are the actual admission paths used by replay callbacks and
			// user moves. Neither may wait for this network operation.
			observer, err := m.enterObserverIntent()
			if err != nil {
				close(reader.proceed)
				<-done
				t.Fatal("listing monopolized observer admission", err)
			}
			observer()
			moveCtx, stop := context.WithTimeout(ctx, 200*time.Millisecond)
			move, err := m.enterMoveIntent(moveCtx)
			stop()
			if err != nil {
				close(reader.proceed)
				<-done
				t.Fatal("listing blocked user move", err)
			}
			switch mode {
			case "detach":
				_, err = store.BeginDetach("server", "repo", false)
			case "move", "root-replaced":
				err = os.Rename(point, filepath.Join(base, "moved"))
				if err == nil && mode == "root-replaced" {
					err = os.MkdirAll(filepath.Join(point, ".filees"), 0700)
				}
			case "new-manifest":
				old.Revision = 9
				err = saveAnchorRemoteTree(record, old)
			case "cancel":
				cancel()
			case "seed-changed":
				err = os.WriteFile(anchorSeedPath(point), []byte(`{"schema":"filees.anchor-seed/v1","revision":9}`), 0600)
			}
			move()
			if err != nil {
				close(reader.proceed)
				<-done
				t.Fatal(err)
			}
			close(reader.proceed)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("listing did not finish")
			}
			got, readErr := loadAnchorRemoteTree(record, root)
			switch mode {
			case "fetch-busy", "writer-busy":
				if readErr != nil || got.Revision != 7 || refresh.target == nil || refresh.cursor != 0 {
					t.Fatal("busy fetch lost cursor or published receipt", got, refresh, readErr)
				}
				m.refreshRemoteTree(t.Context(), record, nil, refresh)
				if busyCalls != 2 || refresh.target == nil || refresh.cursor != 0 {
					t.Fatal("next tick relisted/skipped pending fetch", busyCalls, refresh)
				}
			case "normal":
				if readErr != nil || got.Revision != 8 {
					t.Fatal("fresh listing not published", got, readErr)
				}
				if m.runtimeOf(anchorKey(record)).Phase != "ready" {
					t.Fatal("successful persisted pass did not clear metadata failure")
				}
			case "move", "root-replaced", "seed-changed":
				if !os.IsNotExist(readErr) {
					t.Fatal("stale listing created a manifest", got, readErr)
				}
			case "seed":
				if readErr != nil || got.Revision != 8 {
					t.Fatal("seed baseline lost", got, readErr)
				}
				fault := m.runtimeOf(anchorKey(record))
				if fault.Phase != "ready" {
					t.Fatal("successful seed projection did not complete", fault)
				}
			default:
				if readErr != nil || !reflect.DeepEqual(got, old) {
					t.Fatal("stale listing replaced baseline", got, old, readErr)
				}
			}
			if mode == "fetch-busy" && m.runtimeOf(anchorKey(record)).Phase != "failed" {
				t.Fatal("busy pass erased prior metadata fault")
			}
			if mode == "new-manifest" {
				previous := old
				previous.Revision = 7
				pending := previous
				pending.Revision = 8
				m.refreshRemoteTree(t.Context(), record, nil, &anchorTreeRefresh{baseline: &previous, target: &pending})
				got, err := loadAnchorRemoteTree(record, root)
				if err != nil || got.Revision != 9 {
					t.Fatal("later batch overwrote newer manifest", got, err)
				}
			}
		})
	}
}

func TestAnchorProjectionFetchBusyWaitsWithoutMaskingOtherErrors(t *testing.T) {
	busy := errors.New("connected provider tree-set refused: 0x800700aa")
	if !errors.Is(anchorProjectionProviderResult(busy), commit.ErrLocalStatusBusy) {
		t.Fatal("active fetch did not wait")
	}
	refused := errors.New("connected provider tree-set refused: 0x80070005")
	if anchorProjectionProviderResult(refused) != refused || anchorProjectionProviderResult(nil) != nil {
		t.Fatal("non-busy result changed")
	}
}
