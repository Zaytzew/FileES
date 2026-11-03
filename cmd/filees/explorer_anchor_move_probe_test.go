//go:build windows && native_cfapi_probe && !nocfapi

package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filees/pkg/activity"
	"filees/pkg/client"
	"filees/pkg/commit"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"filees/pkg/talk"
	"filees/pkg/watcher"
	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

type anchorMoveProbeClient struct {
	anchorBatchProbeReader
	fetches, sends atomic.Int32
	interrupt      string
	duringTransfer func()
}

func (c *anchorMoveProbeClient) HistoryFetchFile(ctx context.Context, target string, revision int64, out string) (int64, error) {
	c.fetches.Add(1)
	return c.anchorBatchProbeReader.HistoryFetchFile(ctx, target, revision, out)
}
func (c *anchorMoveProbeClient) RemoteTreeMovesEnabled() bool { return true }
func (c *anchorMoveProbeClient) HistoryRepositoryUUID(ctx context.Context, target string) (string, error) {
	return c.Client.(interface {
		HistoryRepositoryUUID(context.Context, string) (string, error)
	}).HistoryRepositoryUUID(ctx, c.target(target))
}
func (c *anchorMoveProbeClient) RemoteTreeMove(ctx context.Context, move client.RemoteTreeMove) (*client.RemoteTreeReceipt, error) {
	c.sends.Add(1)
	if c.duringTransfer != nil {
		c.duringTransfer()
	}
	original := move
	move.RootURL = c.actual
	got, err := c.Client.(client.RemoteTreeMover).RemoteTreeMove(ctx, move)
	if got != nil {
		got.RemoteTreeMove = original
	}
	if err == nil && c.interrupt == "reply" {
		c.interrupt = ""
		return nil, errors.New("isolated lost reply")
	}
	return got, err
}
func (c *anchorMoveProbeClient) InspectRemoteTreeMove(ctx context.Context, move client.RemoteTreeMove) (*client.RemoteTreeReceipt, error) {
	original := move
	move.RootURL = c.actual
	got, err := c.Client.(client.RemoteTreeMover).InspectRemoteTreeMove(ctx, move)
	if got != nil {
		got.RemoteTreeMove = original
	}
	return got, err
}
func (c *anchorMoveProbeClient) LocalTreeMetadata(ctx context.Context, wc, phase string, move client.RemoteTreeMove, rev int64) (string, error) {
	move.RootURL = c.actual
	got, err := c.Client.(client.LocalTreeReconciler).LocalTreeMetadata(ctx, wc, phase, move, rev)
	if err == nil && c.interrupt == phase {
		c.interrupt = ""
		return "", errors.New("isolated interruption after " + phase)
	}
	return got, err
}

func TestAnchorTreeMoveNativeEndToEnd(t *testing.T) {
	for _, scenario := range []string{"", "remote", "reply", "stage", "ack", "restart", "nested", "nested-remote", "explorer-local", "explorer-mixed", "explorer-reply", "explorer-populated", "explorer-stale-directory", "explorer-throttled", "explorer-legacy-manifest", "explorer-legacy-reply", "explorer-legacy-file", "explorer-legacy-file-reply"} {
		t.Run("phase-"+scenario, func(t *testing.T) {
			interrupt := scenario
			explorer := strings.HasPrefix(scenario, "explorer-")
			if explorer {
				interrupt = ""
				if strings.HasSuffix(scenario, "-reply") {
					interrupt = "reply"
				}
			}
			if scenario == "nested" {
				interrupt = ""
			}
			if scenario == "nested-remote" {
				interrupt = "remote"
			}
			helper, native := probeTool(t, "FILEES_CFAPI"), probeTool(t, "FILEES_SVN_PROBE")
			cli, admin := probeTool(t, "FILEES_PROBE_SVN"), probeTool(t, "FILEES_PROBE_SVNADMIN")
			root := t.TempDir()
			repo, seed, point := filepath.Join(root, "repo"), filepath.Join(root, "seed"), filepath.Join(root, "point")
			src, dst := "źródło", "cel"
			if strings.HasPrefix(scenario, "nested") || explorer {
				dst = "01_PROJEKT/nowa nazwa"
				if err := os.MkdirAll(filepath.Join(seed, "01_PROJEKT"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			probeRun(t, root, admin, "create", repo)
			if err := os.MkdirAll(filepath.Join(seed, src), 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"local.txt", "cloud.txt"} {
				if err := os.WriteFile(filepath.Join(seed, src, name), []byte("original bytes\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			populated := scenario == "explorer-populated" || scenario == "explorer-stale-directory"
			if populated {
				for i := 0; i < 48; i++ {
					name := fmt.Sprintf("leaf-%03d-long-enough-to-grow-directory-index.txt", i)
					if err := os.WriteFile(filepath.Join(seed, src, name), []byte("remote leaf\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			uri := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(repo)}).String()
			probeRun(t, root, cli, "import", "-q", "-m", "move seed", seed, uri)
			probeRun(t, root, cli, "checkout", "-q", "--depth", "empty", uri, point)
			if err := os.MkdirAll(filepath.Join(point, ".filees", "state"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if out, err := exec.Command(helper, "unregister", "--root", point).CombinedOutput(); err != nil {
					t.Errorf("unregister %v %s", err, out)
				}
			})
			svn := client.New(client.Options{SvnPath: cli, NativeSVNPath: native, Timeout: time.Minute})
			authority := "svn+ssh://_filees-client@example/11111111-1111-4111-8111-111111111111"
			store, err := localrepo.Open(filepath.Join(root, "lifecycle.json"))
			if err != nil {
				t.Fatal(err)
			}
			record, err := store.BeginAnchorAttach("server", "repo", point, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.ApproveAttach(record.OperationID, "server", "repo", authority, "rw"); err != nil {
				t.Fatal(err)
			}
			record, err = store.MarkAttached(record.OperationID, "repo")
			if err != nil {
				t.Fatal(err)
			}
			server := ipcserver.New("unused")
			state := server.RegisterRepoAccess("repo", authority, point, "server", "rw")
			// This isolated manager has no ordinary sync poller. Supply its
			// confirmed HEAD observation after the successful fixture import.
			state.SetObservedHeadRevision(1)
			reader := &anchorMoveProbeClient{anchorBatchProbeReader: anchorBatchProbeReader{Client: svn, actual: uri, authority: authority}}
			journal, err := activity.Open(filepath.Join(root, "activity.json"), 20)
			if err != nil {
				t.Fatal(err)
			}
			service := &commit.Service{Cli: svn}
			service.BindWorkingCopy("repo", point)
			state.SetLocalStatusFunc(func(ctx context.Context, paths []string, confirm func([]client.StatusEntry) error) error {
				return service.WithLocalStatus(ctx, point, paths, confirm)
			})
			state.SetAdoptFunc(func(ctx context.Context, rel string, revision int64) error {
				_, err := svn.(interface {
					UpdateAdoptPath(context.Context, string, string, int64) (string, error)
				}).UpdateAdoptPath(ctx, point, rel, revision)
				return err
			})
			state.SetTreeMutationFunc(func(ctx context.Context, src, dst string, p *watcher.TreeMoveSnapshot, op func(*watcher.TreeMoveSnapshot) error, finish func() error) error {
				return service.WithRemoteTreeMove(ctx, point, src, dst, p, op, finish)
			})
			m := &anchorManager{activity: journal, helper: helper, profiles: filepath.Join(root, "profiles.json"), lifecycle: store, repos: server.RepoState, newSVN: func(string) (client.Client, error) { return reader, nil }, log: talk.With("move-native"), stateEvery: time.Hour, options: &anchorOptions{}, localIntentMu: &sync.Mutex{}}
			m.options.servers.Store(map[string]bool{"server": true})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			m.running = map[string]anchorConnection{anchorKey(record): {ctx: ctx, cancel: cancel, done: done}}
			go func() { m.keep(ctx, record); close(done) }()
			t.Cleanup(func() { cancel(); <-done })
			waitFor(t, 30*time.Second, "move provider", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.running[anchorKey(record)].bridge != nil })
			waitFor(t, 30*time.Second, "remote tree", func() bool { _, err := os.Stat(anchorTreePath(point)); return err == nil })
			if interrupt != "remote" {
				if err := m.downloadFile(t.Context(), record, src+"/local.txt"); err != nil {
					t.Fatal("adopt local", err)
				}
				if scenario == "explorer-local" {
					if err := m.downloadFile(t.Context(), record, src+"/cloud.txt"); err != nil {
						t.Fatal("adopt second file", err)
					}
				}
				m.mu.Lock()
				activeBridge := m.running[anchorKey(record)].bridge
				m.mu.Unlock()
				cursor := ""
				if err := m.refreshLocalStates(t.Context(), record, activeBridge, &cursor); err != nil {
					t.Fatal("local identity", err)
				}
			}
			baseRevision := int64(1)
			if populated {
				// A genuine second SVN revision, then the normal bounded remote
				// refresh. No bytes are downloaded for the extra remote leaves.
				probeRun(t, root, cli, "mkdir", "-q", "-m", "unrelated HEAD update", uri+"/unrelated")
				state.SetObservedHeadRevision(2)
				m.mu.Lock()
				bridge := m.running[anchorKey(record)].bridge
				m.mu.Unlock()
				refresh := &anchorTreeRefresh{}
				for pass := 0; pass < 10; pass++ {
					m.refreshRemoteTree(t.Context(), record, bridge, refresh)
					if refresh.target == nil {
						break
					}
				}
				guards, id, e := guardAnchorMoveState(record)
				if e != nil {
					t.Fatal(e)
				}
				tree, e := loadAnchorRemoteTree(record, id)
				closeAnchorReleaseGuards(guards)
				if e != nil || tree.Revision != 2 {
					t.Fatal("remote refresh did not advance manifest", e, tree.Revision)
				}
				baseRevision = 2
				metadata, e := m.call(t.Context(), src+"\n", "tree-states", "--root", point)
				if e != nil || !metadata.OK || len(metadata.States) != 1 || !metadata.States[0].Directory ||
					metadata.States[0].Size == nil || *metadata.States[0].Size != 0 || metadata.States[0].Partial {
					t.Fatal("directory index reported as file bytes", metadata, e)
				}
				if scenario == "explorer-stale-directory" {
					// Reproduce a directory stamp omitted by an earlier refresh.
					// The current manifest and every file remain at HEAD; only the
					// byte-free container has its earlier, exact path-bound stamp.
					h, info, e := pinMoveObject(record, src, true)
					if e != nil {
						t.Fatal(e)
					}
					closeAnchorReleaseGuards([]windows.Handle{h})
					old, _ := anchorRemoteIdentity(src, 1, 0)
					current, _ := anchorRemoteIdentity(src, 2, 0)
					if e := bridge.connectedCommand(t.Context(), "tree-identity", "tree-identity", src, moveObjectID(anchorReleaseID(info)), current, old); e != nil {
						t.Fatal("reproduce omitted directory metadata", e)
					}
				}
			}
			if strings.HasPrefix(scenario, "explorer-legacy-") {
				forceMoveLegacyManifest(t, m, record, src, strings.HasPrefix(scenario, "explorer-legacy-file"))
			}
			manifest := filepath.Join(point, ".filees", "state", "manifest.json")
			scanner, err := watcher.NewScanner(watcher.Options{WC: point, StatePath: manifest, UseMD5: false, PublicationPending: func() bool { return commit.HasPendingLocalMutation(point) }})
			if err != nil {
				t.Fatal(err)
			}
			scanCtx, stop := context.WithCancel(t.Context())
			events := scanner.Start(scanCtx)
			waitFor(t, 5*time.Second, "scanner baseline", func() bool { p, err := scanner.CapturePublication([]string{src}); return err == nil && p.Sequence > 0 })
			stop()
			for range events {
			}
			service.FenceTreeMove = scanner.WithTreeMove
			service.RecoverTreeMove = scanner.WithTreeMoveRecovery
			uuidRepo, err := svn.(interface {
				HistoryRepositoryUUID(context.Context, string) (string, error)
			}).HistoryRepositoryUUID(t.Context(), uri)
			if err != nil {
				t.Fatal(err)
			}
			move := client.RemoteTreeMove{RootURL: authority, UUID: uuidRepo, BaseRevision: baseRevision, OperationID: uuid.NewString(), Source: src, Destination: dst, Message: "isolated tree move"}
			oldFetch := reader.fetches.Load()
			if interrupt != "remote" {
				reader.interrupt = interrupt
			}
			if interrupt == "restart" {
				reader.interrupt = "ack"
			}
			if explorer {
				// Native pre-effect refusal must preserve the source, and a
				// new gesture on the same provider must then be usable.
				state.SetTreeMutationFunc(nil)
				if e := os.Rename(filepath.Join(point, src), filepath.Join(point, dst)); e == nil || reader.sends.Load() != 0 || commit.HasPendingRemoteTree(point) {
					t.Fatal("unavailable writer was bypassed", e)
				}
				state.SetTreeMutationFunc(func(ctx context.Context, src, dst string, p *watcher.TreeMoveSnapshot, op func(*watcher.TreeMoveSnapshot) error, finish func() error) error {
					return service.WithRemoteTreeMove(ctx, point, src, dst, p, op, finish)
				})
				busy, e := os.OpenFile(filepath.Join(point, src, "local.txt"), os.O_RDWR, 0600)
				if e != nil {
					t.Fatal(e)
				}
				e = os.Rename(filepath.Join(point, src), filepath.Join(point, dst))
				busy.Close()
				if e == nil || reader.sends.Load() != 0 || commit.HasPendingRemoteTree(point) {
					t.Fatal("busy file was bypassed", e)
				}
				if scenario == "explorer-throttled" {
					reader.duringTransfer = func() {
						m.mu.Lock()
						bridge := m.running[anchorKey(record)].bridge
						m.mu.Unlock()
						// Actual native/SVN send in progress: ticks must not enter
						// the helper, mutate metadata or delay the next remote pass.
						cursor := "retained"
						if e := m.refreshLocalStates(ctx, record, bridge, &cursor); !errors.Is(e, commit.ErrLocalStatusBusy) || cursor != "retained" {
							t.Error("local tick entered transfer", e, cursor)
						}
						if e := m.refreshDirectoryStates(ctx, record, bridge, &anchorDirectoryCursor{}); !errors.Is(e, commit.ErrLocalStatusBusy) {
							t.Error("directory tick entered transfer", e)
						}
						refresh := &anchorTreeRefresh{}
						m.refreshRemoteTree(ctx, record, bridge, refresh)
						if refresh.target != nil || !refresh.next.IsZero() {
							t.Error("deferred remote tick changed its cursor/backoff")
						}
					}
					leave, e := m.enterObserverIntent()
					if e != nil {
						t.Fatal(e)
					}
					result := make(chan error, 1)
					go func() { result <- os.Rename(filepath.Join(point, src), filepath.Join(point, dst)) }()
					waitFor(t, 5*time.Second, "Explorer waiting for observation", func() bool { return m.moveWaiters.Load() == 1 })
					if reader.sends.Load() != 0 {
						t.Error("remote send bypassed active observer")
					}
					leave()
					select {
					case err = <-result:
					case <-time.After(40 * time.Second):
						t.Fatal("Explorer admission did not complete")
					}
				} else {
					err = os.Rename(filepath.Join(point, src), filepath.Join(point, dst))
				}
				if err == nil {
					waitFor(t, 30*time.Second, "Explorer move retirement", func() bool { return reader.sends.Load() == 1 && !commit.HasPendingRemoteTree(point) })
				}
			} else if interrupt == "" || interrupt == "remote" {
				adapter := anchorTreeMoveAdapter{m}
				selection := contract.RepoAnchorMoveSelection{ServerID: "server", RepoID: "repo", Source: src, Destination: dst}
				preview, e := adapter.MovePlan(t.Context(), selection)
				if e != nil || reader.sends.Load() != 0 || commit.HasPendingRemoteTree(point) {
					t.Fatal("preview had an effect", e)
				}
				if e := adapter.MoveExecute(t.Context(), contract.RepoAnchorMovePayload{RepoAnchorMoveSelection: selection, Fingerprint: strings.Repeat("ab", 32)}); e == nil || reader.sends.Load() != 0 {
					t.Fatal("stale consent reached remote")
				}
				err = adapter.MoveExecute(t.Context(), contract.RepoAnchorMovePayload{RepoAnchorMoveSelection: selection, Fingerprint: preview.Fingerprint})
			} else {
				err = m.moveTree(t.Context(), record, move)
			}
			if (interrupt == "" || interrupt == "remote") && err != nil {
				t.Fatal("move", err)
			}
			if interrupt != "" && interrupt != "remote" {
				if err == nil || !commit.HasPendingRemoteTree(point) {
					t.Fatal("interruption lost fence", err)
				}
				location := src
				if _, err := os.Stat(filepath.Join(point, dst)); err == nil {
					location = dst
				}
				if err := os.WriteFile(filepath.Join(point, location, "local.txt"), []byte("later unsent edit\n"), 0600); err != nil {
					t.Fatal(err)
				}
				fresh, err := watcher.NewScanner(watcher.Options{WC: point, StatePath: manifest, PublicationPending: func() bool { return commit.HasPendingLocalMutation(point) }})
				if err != nil {
					t.Fatal(err)
				}
				service.RecoverTreeMove = fresh.WithTreeMoveRecovery
				if interrupt == "restart" {
					cancel()
					<-done
					// Actual startup can connect Windows before its RW writer/scanner
					// callback is installed. Only that local readiness may be retried.
					state.SetTreeMutationFunc(nil)
					timer := time.AfterFunc(500*time.Millisecond, func() {
						state.SetTreeMutationFunc(func(ctx context.Context, src, dst string, p *watcher.TreeMoveSnapshot, op func(*watcher.TreeMoveSnapshot) error, finish func() error) error {
							return service.WithRemoteTreeMove(ctx, point, src, dst, p, op, finish)
						})
					})
					t.Cleanup(func() { timer.Stop() })
					m = &anchorManager{activity: journal, helper: helper, profiles: filepath.Join(root, "profiles.json"), lifecycle: store, repos: server.RepoState, newSVN: func(string) (client.Client, error) { return reader, nil }, log: talk.With("fresh-move-native"), stateEvery: time.Hour, options: m.options}
					ctx, cancel = context.WithCancel(t.Context())
					done = make(chan struct{})
					m.running = map[string]anchorConnection{anchorKey(record): {ctx: ctx, cancel: cancel, done: done}}
					go func() { m.keep(ctx, record); close(done) }()
					waitFor(t, 30*time.Second, "fresh provider", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.running[anchorKey(record)].bridge != nil })
					waitFor(t, 30*time.Second, "automatic fresh-provider recovery", func() bool { return !commit.HasPendingRemoteTree(point) })
				}
				m.mu.Lock()
				bridge := m.running[anchorKey(record)].bridge
				m.mu.Unlock()
				if commit.HasPendingRemoteTree(point) {
					if err := m.recoverTreeMove(t.Context(), record, bridge); err != nil {
						t.Fatal("recover", err)
					}
				}
			}
			if reader.sends.Load() != 1 || commit.HasPendingRemoteTree(point) {
				t.Fatal("replayed or still fenced", reader.sends.Load())
			}
			if reader.fetches.Load() != oldFetch {
				t.Fatal("move hydrated bytes")
			}
			if _, err := os.Stat(filepath.Join(point, src)); !os.IsNotExist(err) {
				t.Fatal("source remains", err)
			}
			if scenario == "explorer-populated" || scenario == "explorer-stale-directory" {
				command := exec.Command(cli, "status", "--xml", dst+"/local.txt")
				command.Dir = point
				raw, e := command.CombinedOutput()
				if e != nil || strings.Contains(string(raw), "<entry") || strings.Contains(string(raw), `copied="true"`) {
					t.Fatal("Explorer move left a copied-add child", e, string(raw))
				}
			}
			if interrupt != "" && interrupt != "remote" {
				raw, err := os.ReadFile(filepath.Join(point, dst, "local.txt"))
				if err != nil || string(raw) != "later unsent edit\n" {
					t.Fatal("lost later bytes", err)
				}
				command := exec.Command(cli, "status", dst)
				command.Dir = point
				rawStatus, statusErr := command.CombinedOutput()
				if statusErr != nil {
					t.Fatal(statusErr, string(rawStatus))
				}
				out := string(rawStatus)
				if !strings.Contains(out, "local.txt") {
					t.Fatal("later edit falsely acknowledged", out)
				}
			}
			if raw, err := os.ReadFile(filepath.Join(point, dst, "cloud.txt")); err != nil || string(raw) != "original bytes\n" {
				t.Fatal("fetch new identity", err, string(raw))
			}
			wantFetch := oldFetch + 1
			if scenario == "explorer-local" {
				wantFetch = oldFetch
			}
			if reader.fetches.Load() != wantFetch {
				t.Fatal("unexpected explicit fetch count", reader.fetches.Load())
			}
			if err := m.waitDownloaded(t.Context(), record, dst+"/cloud.txt"); err != nil {
				t.Fatal("finish adoption", err)
			}
			// Completion cleanup touches metadata only and is idempotent after retirement.
			guards, id, err := guardAnchorMoveState(record)
			if err != nil {
				t.Fatal(err)
			}
			if err := cleanupCompletedTreeMove(t.Context(), record, id); err != nil {
				t.Fatal(err)
			}
			if err := cleanupCompletedTreeMove(t.Context(), record, id); err != nil {
				t.Fatal(err)
			}
			closeAnchorReleaseGuards(guards)
		})
	}
}

// Reproduce the real refresh transition without sleeps/races: the bound
// baseline still has the legacy path, while the physical objects have their
// canonical stamp. Other nodes, revisions, FileIDs and bytes remain untouched.
func forceMoveLegacyManifest(t *testing.T, m *anchorManager, record localrepo.Record, rel string, withFile bool) {
	t.Helper()
	// stateEvery is deliberately one hour in this fixture. Drive the real
	// bounded observer when its first turn yielded to adoption, rather than
	// waiting for a periodic turn that cannot run within the readiness window.
	refresh := &anchorTreeRefresh{}
	waitFor(t, 30*time.Second, "canonical baseline before legacy transition", func() bool {
		m.mu.Lock()
		bridge := m.running[anchorKey(record)].bridge
		m.mu.Unlock()
		if bridge == nil {
			return false
		}
		m.refreshRemoteTree(t.Context(), record, bridge, refresh)
		guards, root, err := guardAnchorMoveState(record)
		if err != nil {
			return false
		}
		defer closeAnchorReleaseGuards(guards)
		tree, err := loadAnchorRemoteTree(record, root)
		if err != nil {
			return false
		}
		wanted, err := anchorRemoteIdentity(rel, tree.Revision, 0)
		if err != nil {
			return false
		}
		for _, n := range tree.Nodes {
			if n.Path == rel {
				return n.Identity == wanted
			}
		}
		return false
	})
	leave, err := m.enterMoveIntent(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	guards, root, err := guardAnchorMoveState(record)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAnchorReleaseGuards(guards)
	tree, err := loadAnchorRemoteTree(record, root)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{rel}
	if withFile {
		paths = append(paths, rel+"/cloud.txt")
	}
	wanted := make(map[string]string, len(paths))
	for _, path := range paths {
		for _, n := range tree.Nodes {
			if n.Path == path {
				size := n.Size
				if n.Kind == "dir" {
					size = 0
				}
				id, err := anchorRemoteIdentity(path, tree.Revision, size)
				if err != nil || n.Identity != id {
					t.Fatal("fixture manifest was not canonical", err)
				}
				wanted[path] = id
			}
		}
	}
	if len(wanted) != len(paths) {
		t.Fatal("selected object absent from bound manifest")
	}
	a, err := m.call(t.Context(), strings.Join(paths, "\n")+"\n", "tree-states", "--root", record.LocalPath)
	if err != nil || !a.OK || len(a.States) != len(paths) {
		t.Fatal("physical fixture metadata unavailable", a, err)
	}
	for i, path := range paths {
		s := a.States[i]
		if !s.OK || s.Directory != (i == 0) || s.Identity != wanted[path] ||
			(i != 0 && (!s.Placeholder || s.Local || !s.InSync || s.OnDisk != 0 || s.Modified != 0)) {
			t.Fatal("physical object was not canonical and remote", s)
		}
	}
	for i, n := range tree.Nodes {
		if _, selected := wanted[n.Path]; selected {
			t.Logf("forced legacy object: kind=%s manifest size=%d, bound revision=%d", n.Kind, n.Size, tree.Revision)
			tree.Nodes[i].Identity = n.Path
		}
	}
	if err := saveAnchorRemoteTree(record, tree); err != nil {
		t.Fatal(err)
	}
}
