//go:build windows && native_cfapi_probe && !nocfapi

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	"filees/pkg/anchorqueue"
	"filees/pkg/client"
	"filees/pkg/commit"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"filees/pkg/talk"
	"filees/pkg/watcher"
)

// Real pinned SVN reads through the bridge, with NT requester names, in an
// isolated file:// repository. No live registration, service or document.
func TestAnchorDemandNativeSVNTrace(t *testing.T) {
	native := probeTool(t, "FILEES_SVN_PROBE")
	cli, admin := probeTool(t, "FILEES_PROBE_SVN"), probeTool(t, "FILEES_PROBE_SVNADMIN")
	root := t.TempDir()
	repo, source := filepath.Join(root, "repo"), filepath.Join(root, "source")
	probeRun(t, root, admin, "create", repo)
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("fixture-data\n", 16384)
	if err := os.WriteFile(filepath.Join(source, "small.txt"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	uri := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(repo)}).String()
	probeRun(t, root, cli, "import", "-q", "-m", "isolated demand fixture", source, uri)
	for _, tc := range []struct {
		program, want string
		batch         bool
	}{
		{`\Device\HarddiskVolume3\Apps\okular.exe`, "demand", false},
		{`\Device\HarddiskVolume3\Windows\SearchIndexer.exe`, "background", false},
		{`\Device\HarddiskVolume3\Apps\reader.exe`, "background", true},
	} {
		t.Run(tc.want+filepath.Base(tc.program), func(t *testing.T) {
			trace, stop := traceTestCollector(t)
			out := filepath.Join(t.TempDir(), "copy.txt")
			svn := client.New(client.Options{NativeSVNPath: native, SvnPath: filepath.Join(root, "absent.exe"), Timeout: time.Minute})
			guard := newAnchorGuard(talk.Logger{})
			if tc.batch {
				defer guard.authorize(tc.program, "small.txt")()
			}
			helper, bridgeDone := runAnchorBridge(t, &anchorBridge{trace: trace.connection(root), guard: guard,
				materialize: func(ctx context.Context, identity string) (string, int64, error) {
					_, err := svn.(anchorFileReader).HistoryFetchFile(ctx, uri+"/"+identity, 1, out)
					return out, 1, err
				}})
			if _, err := io.WriteString(helper.toDaemon, "fetch\t7\t0\t212992\tsmall.txt\t"+tc.program+"\n"); err != nil {
				t.Fatal(err)
			}
			if answer := helper.answer(t); answer[0] != "ok" {
				t.Fatal(answer)
			}
			helper.closeOut()
			<-bridgeDone // drain producer before stopping diagnostics
			stop()
			var fetched bool
			for _, row := range traceTestRows(t, trace) {
				if row.Command != nil && row.Command.Operation == "fetch-file" {
					if row.Command.Admission != tc.want {
						t.Fatalf("priority lost in adapter: %+v", row.Command)
					}
					fetched = fetched || row.Command.Phase == "process" && row.Command.Outcome == "ok"
				}
			}
			if !fetched || trace.dropped.Load() != 0 {
				t.Fatal("missing fetch evidence")
			}
			if got, err := os.ReadFile(out); err != nil || string(got) != body {
				t.Fatal("wrong revision bytes", err)
			}
		})
	}
}

// Lifecycle keeps a production-shaped authority; only the isolated reader
// substitutes its file:// fixture. This does not weaken production admission.
type anchorBatchProbeReader struct {
	client.Client
	actual, authority string
	proofCalls        *atomic.Int32
}

func (r anchorBatchProbeReader) target(target string) string {
	return r.actual + strings.TrimPrefix(target, r.authority)
}
func (r anchorBatchProbeReader) Revision(ctx context.Context, target string) (int64, error) {
	return r.Client.Revision(ctx, r.target(target))
}
func (r anchorBatchProbeReader) HistoryListTree(ctx context.Context, target string, revision int64, out string) (client.HistoryTreeSummary, error) {
	return r.Client.(anchorTreeReader).HistoryListTree(ctx, r.target(target), revision, out)
}
func (r anchorBatchProbeReader) HistoryFetchFile(ctx context.Context, target string, revision int64, out string) (int64, error) {
	return r.Client.(anchorFileReader).HistoryFetchFile(ctx, r.target(target), revision, out)
}

func (r anchorBatchProbeReader) HistoryRepositoryUUID(ctx context.Context, target string) (string, error) {
	return r.Client.(interface {
		HistoryRepositoryUUID(context.Context, string) (string, error)
	}).HistoryRepositoryUUID(ctx, r.target(target))
}

func (r anchorBatchProbeReader) UpdateAdoptPath(ctx context.Context, wc, rel string, rev int64) (string, error) {
	return r.Client.(interface {
		UpdateAdoptPath(context.Context, string, string, int64) (string, error)
	}).UpdateAdoptPath(ctx, wc, rel, rev)
}

func (r anchorBatchProbeReader) LocalFileDeletePreflight(ctx context.Context, wc string, request client.RemoteFileDelete) (client.LocalFileDeleteProof, error) {
	request.RootURL = r.target(request.RootURL)
	return r.Client.(client.LocalFileDeletePreflighter).LocalFileDeletePreflight(ctx, wc, request)
}

func (r anchorBatchProbeReader) InspectPathExclusion(ctx context.Context, wc, rel string) (client.PathExclusion, error) {
	result, err := r.Client.(anchorReleaseExclusionReader).InspectPathExclusion(ctx, wc, rel)
	result.URL = r.authority + strings.TrimPrefix(result.URL, r.actual)
	result.RepositoryRootURL = r.authority + strings.TrimPrefix(result.RepositoryRootURL, r.actual)
	return result, err
}

func (r anchorBatchProbeReader) RequireRetainedPathSupport(ctx context.Context) error {
	return r.Client.(anchorReleaseExcluder).RequireRetainedPathSupport(ctx)
}

func (r anchorBatchProbeReader) ExcludeRetainedPath(ctx context.Context, wc, rel, retained string, b client.RetainedPathBinding) error {
	b.URL = r.target(b.URL)
	return r.Client.(anchorReleaseExcluder).ExcludeRetainedPath(ctx, wc, rel, retained, b)
}

func (r anchorBatchProbeReader) RequireRetainedResumeSupport(ctx context.Context) error {
	return r.Client.(anchorReleaseResumer).RequireRetainedResumeSupport(ctx)
}

func (r anchorBatchProbeReader) ResumeRetainedPath(ctx context.Context, wc, rel, retained string, b client.RetainedPathBinding) error {
	b.URL = r.target(b.URL)
	return r.Client.(anchorReleaseResumer).ResumeRetainedPath(ctx, wc, rel, retained, b)
}

func (r anchorBatchProbeReader) InspectRetainedRemote(ctx context.Context, target string) (client.RetainedRemoteIdentity, error) {
	if r.proofCalls != nil {
		r.proofCalls.Add(1)
	}
	result, err := r.Client.(anchorReleaseRemoteReader).InspectRetainedRemote(ctx, r.target(target))
	result.URL = target
	return result, err
}

// Own disposable SVN and CFAPI point only. This is a native download/consent
// regression and guarded release round-trip, not GUI/CAD reception.
func TestAnchorBatchNativeDownloadsPastAutomaticGuard(t *testing.T) {
	helper, native := probeTool(t, "FILEES_CFAPI"), probeTool(t, "FILEES_SVN_PROBE")
	helper = filepath.Clean(helper)
	cli, admin := probeTool(t, "FILEES_PROBE_SVN"), probeTool(t, "FILEES_PROBE_SVNADMIN")
	root := t.TempDir()
	repo, source, point := filepath.Join(root, "repo"), filepath.Join(root, "source"), filepath.Join(root, "point")
	probeRun(t, root, admin, "create", repo)
	if err := os.MkdirAll(filepath.Join(source, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, "folder-b"), 0700); err != nil {
		t.Fatal(err)
	}
	for i := range 24 {
		if err := os.WriteFile(filepath.Join(source, "folder", fmt.Sprintf("file-%02d.txt", i)), []byte("approved bytes"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	uri := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(repo)}).String()
	probeRun(t, root, cli, "import", "-q", "-m", "batch fixture", source, uri)
	probeRun(t, root, cli, "checkout", "-q", "--depth", "empty", uri, point)
	if err := os.Mkdir(filepath.Join(point, ".filees"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if out, err := exec.Command(helper, "unregister", "--root", point).CombinedOutput(); err != nil {
			t.Errorf("unregister: %s %v", out, err)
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
	// No sync poller runs in this fixture; the preceding import confirms r1.
	state.SetObservedHeadRevision(1)
	if err := os.Mkdir(filepath.Join(point, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	scanner, err := watcher.NewScanner(watcher.Options{WC: point, StatePath: filepath.Join(point, ".filees", "state", "manifest.json"), PublicationPending: func() bool { return commit.HasPendingFileRelease(point) }})
	if err != nil {
		t.Fatal(err)
	}
	service := &commit.Service{Cli: svn, FenceFileRelease: scanner.WithCleanFileMutation}
	service.BindWorkingCopy("repo", point)
	var bootstrapBusy atomic.Bool
	var bootstrapRefusals atomic.Int32
	bootstrapBusy.Store(true)
	state.SetLocalStatusFunc(func(ctx context.Context, paths []string, confirm func([]client.StatusEntry) error) error {
		if bootstrapBusy.Load() {
			bootstrapRefusals.Add(1)
			return commit.ErrLocalStatusBusy
		}
		return service.WithLocalStatus(ctx, point, paths, confirm)
	})
	state.SetLocalSubtreeStatusFunc(func(ctx context.Context, rel []string, confirm func([]client.StatusEntry) error) error {
		return service.WithLocalSubtreeStatus(ctx, point, rel, confirm)
	})
	state.SetLocalMetadataGuardFunc(func(ctx context.Context, operation func() error) error {
		return service.WithLocalMetadataGuard(ctx, point, operation)
	})
	state.SetAdoptFunc(func(ctx context.Context, rel string, revision int64) error {
		return service.AdoptPath(ctx, point, rel, revision)
	})
	state.SetFileReleaseFunc(func(ctx context.Context, rel string, recovery bool, op, finish func() error) error {
		return service.WithFileRelease(ctx, point, rel, recovery, op, finish)
	})
	journal, err := activity.Open(filepath.Join(root, "activity.json"), 20)
	if err != nil {
		t.Fatal(err)
	}
	var remoteProofCalls atomic.Int32
	m := &anchorManager{activity: journal, helper: helper, profiles: filepath.Join(root, "profiles.json"), lifecycle: store, repos: server.RepoState, newSVN: func(string) (client.Client, error) {
		return anchorBatchProbeReader{Client: svn, actual: uri, authority: authority, proofCalls: &remoteProofCalls}, nil
	}, log: talk.With("batch-native"), stateEvery: time.Hour, options: &anchorOptions{}}
	m.options.servers.Store(map[string]bool{record.ServerID: true})
	prehydrateAnchorWithoutAdoption(t, m, record, "folder/file-23.txt", filepath.Join(source, "folder", "file-23.txt"))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	m.running = map[string]anchorConnection{anchorKey(record): {root: point, ctx: ctx, cancel: cancel, done: done}}
	go func() { m.keep(ctx, record); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, 30*time.Second, "connected batch provider", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.running[anchorKey(record)].bridge != nil })
	waitFor(t, 30*time.Second, "initial remote tree receipt", func() bool {
		_, err := os.Stat(anchorTreePath(point))
		return err == nil
	})
	// Publication needs the seed baseline even when the first physical tree
	// refresh cannot acquire the WC writer. Do not hydrate or fabricate a
	// completed HEAD refresh just to make that revision available.
	waitFor(t, 10*time.Second, "refused initial metadata update", func() bool { return bootstrapRefusals.Load() > 0 })
	if rev, err := anchorMergeBoundRevision(record); err != nil || rev != 1 {
		t.Fatal("seed baseline blocked by writer", rev, err)
	}
	a, err := m.call(t.Context(), "", "file-state", "--root", point, "--rel", "folder/file-00.txt")
	if err != nil || !a.Partial || a.Local || a.Identity != "folder/file-00.txt" {
		t.Fatal("bootstrap changed legacy placeholder", a, err)
	}
	bootstrapBusy.Store(false)
	// Admit real Cloud Files subdirectories only when the opened handle is
	// bound to this exact point. Neither another registered root nor a
	// junction inside the point acquires that permission.
	guards, err := guardAnchorReleaseDirectories(filepath.Join(point, "folder"), point)
	if err != nil {
		t.Fatal("own cloud folder refused", err)
	}
	closeAnchorReleaseGuards(guards)
	foreign := filepath.Join(root, "other-provider")
	if err := os.Mkdir(foreign, 0700); err != nil {
		t.Fatal(err)
	}
	probeRun(t, root, helper, "register", "--root", foreign, "--identity", "another-fixture")
	t.Cleanup(func() { probeRun(t, root, helper, "unregister", "--root", foreign) })
	if answer, err := m.call(t.Context(), "d\t0\tchild\tchild\n", "placeholders", "--root", foreign); err != nil || !answer.OK {
		t.Fatal("foreign cloud folder fixture", answer, err)
	}
	guards, err = guardAnchorReleaseDirectories(filepath.Join(foreign, "child"), point)
	closeAnchorReleaseGuards(guards)
	if err == nil {
		t.Fatal("another registered cloud folder admitted")
	}
	link := filepath.Join(point, "redirected")
	if out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", link, foreign).CombinedOutput(); err != nil {
		t.Fatalf("owned junction fixture: %s %v", out, err)
	}
	guards, err = guardAnchorReleaseDirectories(link, point)
	closeAnchorReleaseGuards(guards)
	if err == nil {
		t.Fatal("junction inside own point admitted")
	}
	adapter := anchorBatchAdapter{manager: m}
	checkAvailability := func(want contract.RepoHeadAvailability) {
		t.Helper()
		states, handled, err := adapter.HeadAvailability(t.Context(), "server", "repo", "", []contract.RepoHeadEntry{{Name: "folder", Kind: "dir", Local: true, Revision: 1}})
		if err != nil || !handled || states["folder"] != want {
			t.Fatal("native content availability", states, handled, err)
		}
	}
	checkAvailability(contract.HeadHybrid) // one fully resident, still unadopted file
	p := contract.RepoAnchorPlanPayload{ServerID: "server", RepoID: "repo", Path: "folder", Action: "download"}
	plan, err := adapter.Plan(t.Context(), p)
	if err != nil || !plan.Directory || plan.Files != 24 || plan.Bytes != 24*14 {
		t.Fatal(plan, err)
	}
	// An unchanged list in a different revision is not the approved list.
	if _, err := adapter.Execute(t.Context(), contract.RepoAnchorBatchPayload{RepoAnchorPlanPayload: p, Fingerprint: "wrong"}); err == nil {
		t.Fatal("unconfirmed selection executed")
	}
	result, err := adapter.Execute(t.Context(), contract.RepoAnchorBatchPayload{RepoAnchorPlanPayload: p, Fingerprint: plan.Fingerprint})
	if err != nil || result.State != "attached" || result.Completed != 24 {
		t.Fatal(result, err)
	}
	checkAvailability(contract.HeadLocal)
	for i := range 24 {
		if b, err := os.ReadFile(filepath.Join(point, "folder", fmt.Sprintf("file-%02d.txt", i))); err != nil || string(b) != "approved bytes" {
			t.Fatal(i, string(b), err)
		}
	}
	if revision, err := svn.Revision(t.Context(), uri); err != nil || revision != 1 {
		t.Fatal("download changed repository", revision, err)
	}
	// Receipts are persisted by the real bridge, only after SVN adoption.
	// Folder completion alone is not used to fabricate per-file journal rows.
	waitFor(t, 5*time.Second, "all batch download receipts", func() bool { return len(journal.List()) == 24 })
	reopened, err := activity.Open(filepath.Join(root, "activity.json"), 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range reopened.List() {
		if row.Stage != activity.Received || row.Revision != 1 || row.Size == nil || *row.Size != 14 {
			t.Fatal(row)
		}
	}
	m.mu.Lock()
	bridge := m.running[anchorKey(record)].bridge
	m.mu.Unlock()
	bridge.guard.mu.Lock()
	left := len(bridge.guard.explicit)
	bridge.guard.mu.Unlock()
	if left != 0 {
		t.Fatal("explicit approvals survived batch", left)
	}

	// Set local state through the production observer only after actual SVN
	// adoption. No fabricated clean marker or unguarded metadata conversion.
	cursor := ""
	if err := m.refreshLocalStates(t.Context(), record, bridge, &cursor); err != nil {
		t.Fatal(err)
	}
	readFolder := func() cfapiAnswer {
		t.Helper()
		a, e := m.call(t.Context(), "folder\n", "tree-states", "--root", point)
		if e != nil || !a.OK || len(a.States) != 1 || !a.States[0].OK {
			t.Fatal("directory observation", a, e)
		}
		return a.States[0]
	}
	observeFolder := func(want bool) {
		t.Helper()
		if err := m.refreshDirectoryStates(t.Context(), record, bridge, &anchorDirectoryCursor{}); err != nil {
			t.Fatal("production directory observer", err)
		}
		if s := readFolder(); s.InSync != want {
			t.Fatal("directory synchronization marker", s, want)
		}
	}
	if err := bridge.setDirectoryState(t.Context(), "folder", readFolder(), false, nil, nil); err != nil {
		t.Fatal(err)
	}
	// A refused parent cannot trap the cursor indefinitely before its peers.
	state.SetLocalSubtreeStatusFunc(func(context.Context, []string, func([]client.StatusEntry) error) error {
		return errors.New("isolated writer temporarily unavailable")
	})
	directoryCursor := &anchorDirectoryCursor{}
	if err := m.refreshDirectoryStates(t.Context(), record, bridge, directoryCursor); err == nil || directoryCursor.after != "" || directoryCursor.solo != 2 {
		t.Fatal("failed group did not schedule isolated retries", err, directoryCursor)
	}
	if readFolder().InSync {
		t.Fatal("refused writer falsely acknowledged parent")
	}
	groupReads := 0
	changeAfterRead := false
	state.SetLocalSubtreeStatusFunc(func(ctx context.Context, rel []string, confirm func([]client.StatusEntry) error) error {
		if len(rel) > 1 {
			groupReads++
		}
		return service.WithLocalSubtreeStatus(ctx, point, rel, func(rows []client.StatusEntry) error {
			if changeAfterRead && len(rel) > 1 {
				changeAfterRead = false
				probeRun(t, point, cli, "propset", "filees:directory-probe", "pending", "folder/file-00.txt")
			}
			return confirm(rows)
		})
	})
	if err := m.refreshDirectoryStates(t.Context(), record, bridge, directoryCursor); err != nil || directoryCursor.after != "" {
		t.Fatal("remaining directory/cycle did not progress", err, directoryCursor.after)
	}
	observeFolder(true)
	if groupReads == 0 {
		t.Fatal("expected a combined native recursive status")
	}
	// A descendant SVN property has no file-byte USN signal. The recursive
	// native status, kept under the writer through ACK, must still find it.
	// External SVN is not serialized by the FileES writer. Force a property
	// edit between the merged read and its first ACK, without editing file bytes.
	if err := bridge.setDirectoryState(t.Context(), "folder", readFolder(), false, nil, nil); err != nil {
		t.Fatal(err)
	}
	changeAfterRead = true
	raced := &anchorDirectoryCursor{}
	if err := m.refreshDirectoryStates(t.Context(), record, bridge, raced); err == nil || changeAfterRead || raced.after != "" || raced.solo != 2 || readFolder().InSync {
		t.Fatal("external change was acknowledged or lost", err, raced)
	}
	observeFolder(false)
	rows, err := svn.(client.LocalSubtreeStatuser).LocalSubtreeStatus(t.Context(), point, "folder")
	if err != nil || len(rows) < 25 {
		t.Fatal("recursive native status omitted children", len(rows), err)
	}
	foundProperty := false
	for _, row := range rows {
		foundProperty = foundProperty || row.Props == "modified"
	}
	if !foundProperty {
		t.Fatal("parent acknowledgement hid a pending descendant property")
	}
	probeRun(t, point, cli, "propdel", "filees:directory-probe", "folder/file-00.txt")
	observeFolder(true)
	p.Action = "release"
	m.localIntentMu = &sync.Mutex{}
	plan, err = adapter.Plan(t.Context(), p)
	if err != nil || plan.Files != 24 {
		t.Fatal("release preview", plan, err)
	}
	queuePath := filepath.Join(root, "release-queue.json")
	m.releaseQueue, err = anchorqueue.Open(queuePath)
	if err != nil {
		t.Fatal(err)
	}
	queued := anchorQueuedBatchAdapter{adapter}
	qp := contract.RepoAnchorQueuePayload{IntentID: "a902d47b-46a6-4eb4-8229-a0120ab1de71", Files: 24,
		RepoAnchorBatchPayload: contract.RepoAnchorBatchPayload{RepoAnchorPlanPayload: p, Fingerprint: strings.Repeat("cd", 32)}}
	if _, err := queued.Queue(t.Context(), qp); !errors.Is(err, ipcserver.ErrAnchorSelectionChanged) || len(m.releaseQueue.List()) != 0 {
		t.Fatal("unknown confirmation accepted", err)
	}
	qp.IntentID = "a902d47b-46a6-4eb4-8229-a0120ab1de72"
	qp.Fingerprint = plan.Fingerprint
	qp.Files = 23
	if _, err := queued.Queue(t.Context(), qp); !errors.Is(err, ipcserver.ErrAnchorSelectionChanged) || len(m.releaseQueue.List()) != 0 {
		t.Fatal("wrong count accepted", err)
	}
	qp.IntentID = "a902d47b-46a6-4eb4-8229-a0120ab1de73"
	qp.Files = 24
	if _, err := queued.Queue(t.Context(), qp); err != nil {
		t.Fatal(err)
	}
	lateFile := filepath.Join(point, "folder", "later-local.txt")
	if err := os.WriteFile(lateFile, []byte("not part of the confirmed snapshot"), 0600); err != nil {
		t.Fatal(err)
	}
	m.localIntentMu.Lock()
	m.tickReleaseQueue(t.Context())
	waitFor(t, 30*time.Second, "busy persisted without effect", func() bool { return !m.releaseQueueActive.Load() })
	if x := m.releaseQueue.List()[0]; x.Result.State != "queued" || x.Result.Completed != 0 || len(x.Snapshot.Paths) != 24 {
		t.Fatal(x)
	}
	m.releaseQueue, err = anchorqueue.Open(queuePath) // queued resumes from disk, not GUI memory
	if err != nil {
		t.Fatal(err)
	}
	m.localIntentMu.Unlock()
	state.SetFileReleaseFunc(func(context.Context, string, bool, func() error, func() error) error {
		return commit.ErrLocalStatusBusy
	})
	m.tickReleaseQueue(t.Context())
	waitFor(t, 30*time.Second, "writer refused before callback", func() bool { return !m.releaseQueueActive.Load() })
	if x := m.releaseQueue.List()[0]; x.Result.State != "queued" || x.Result.Completed != 0 {
		t.Fatal("first-file pre-effect busy required a second confirmation", x)
	}
	calls := 0
	observerCanProceed := make(chan bool, 1)
	state.SetFileReleaseFunc(func(ctx context.Context, rel string, recovery bool, op, finish func() error) error {
		calls++
		if calls == 2 {
			// A pre-effect collision after one confirmed file must wait without
			// holding the global observer/commit intent guard.
			go func() {
				deadline := time.Now().Add(750 * time.Millisecond)
				for time.Now().Before(deadline) {
					if m.localIntentMu.TryLock() {
						m.localIntentMu.Unlock()
						observerCanProceed <- true
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
				observerCanProceed <- false
			}()
			return commit.ErrLocalStatusBusy
		}
		return service.WithFileRelease(ctx, point, rel, recovery, op, finish)
	})
	releaseStarted := time.Now()
	m.tickReleaseQueue(t.Context())
	waitFor(t, 180*time.Second, "durable folder release", func() bool { return !m.releaseQueueActive.Load() })
	t.Logf("24-file confirmed release: %s; redundant remote proof calls=%d", time.Since(releaseStarted), remoteProofCalls.Load())
	if x := m.releaseQueue.List()[0]; x.Result.State != "attached" || x.Result.Completed != 24 || commit.HasPendingFileRelease(point) {
		t.Fatal("release folder", x)
	}
	if !<-observerCanProceed || calls != 25 {
		t.Fatal("mid-batch wait blocked observer or replayed completed files", calls)
	}
	if got := remoteProofCalls.Load(); got != 0 {
		t.Fatal("confirmed batch redundantly verified remote bytes", got)
	}
	if got, err := os.ReadFile(lateFile); err != nil || string(got) != "not part of the confirmed snapshot" {
		t.Fatal("later file changed", err)
	}
	// Retire only the new owned test sentinel before the older clean-directory
	// oracle below; the product intentionally left that untracked file local.
	if err := os.Remove(lateFile); err != nil {
		t.Fatal(err)
	}
	if again, err := queued.Queue(t.Context(), qp); err != nil || again.State != "attached" || len(m.releaseQueue.List()) != 1 {
		t.Fatal("completed confirmation replayed", again, err)
	}
	checkAvailability(contract.HeadRemote)
	observeFolder(true)
	for i := range 24 {
		rel := fmt.Sprintf("folder/file-%02d.txt", i)
		s, err := m.call(t.Context(), "", "file-state", "--root", point, "--rel", rel)
		if err != nil || !s.Partial || s.Local || !anchorRemoteMatches(s.Identity, rel) {
			t.Fatal("not a remote seed", rel, s, err)
		}
		if v, err := svn.(anchorReleaseExclusionReader).InspectPathExclusion(t.Context(), point, rel); err != nil || !v.Excluded || !v.Idle {
			t.Fatal("not excluded", rel, v, err)
		}
	}
	if revision, err := svn.Revision(t.Context(), uri); err != nil || revision != 1 {
		t.Fatal("release changed repository", revision, err)
	}

	// The production remote observer runs in bounded turns under the real WC
	// guard. Keep one adopted file local, then change a different unhydrated
	// file, rename/delete entries and add more than one turn can hold.
	if err := m.downloadFile(t.Context(), record, "folder/file-00.txt"); err != nil {
		t.Fatal(err)
	}
	checkAvailability(contract.HeadHybrid)
	publisher := filepath.Join(root, "publisher")
	probeRun(t, root, cli, "checkout", "-q", uri, publisher)
	for _, item := range []struct{ rel, content string }{
		{"folder/file-00.txt", "changed remotely, keep local"},
		{"folder/file-01.txt", "new remote revision"},
	} {
		if err := os.WriteFile(filepath.Join(publisher, filepath.FromSlash(item.rel)), []byte(item.content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	probeRun(t, publisher, cli, "move", "-q", "folder/file-02.txt", "folder/renamed.txt")
	probeRun(t, publisher, cli, "delete", "-q", "folder/file-03.txt")
	if err := os.Mkdir(filepath.Join(publisher, "new"), 0700); err != nil {
		t.Fatal(err)
	}
	for i := range 80 {
		if err := os.WriteFile(filepath.Join(publisher, "new", fmt.Sprintf("new-%02d.txt", i)), []byte("fresh remote"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	probeRun(t, publisher, cli, "add", "-q", "new")
	probeRun(t, publisher, cli, "commit", "-q", "-m", "remote tree revision")
	state.SetObservedHeadRevision(2)
	refresh := &anchorTreeRefresh{}
	m.refreshRemoteTree(t.Context(), record, bridge, refresh)
	if refresh.target == nil || refresh.cursor != 64 {
		t.Fatal("remote turn was not bounded", refresh.cursor)
	}
	// Stop the actual fixture provider after the first bounded turn. Discard
	// the manager, lifecycle handle and in-memory cursor, as on daemon restart;
	// reconnect must replay the already effected metadata from the old receipt.
	beforeRestart, err := os.ReadFile(anchorTreePath(point))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done
	store, err = localrepo.Open(filepath.Join(root, "lifecycle.json"))
	if err != nil {
		t.Fatal(err)
	}
	journal, err = activity.Open(filepath.Join(root, "activity.json"), 20)
	if err != nil {
		t.Fatal(err)
	}
	m = &anchorManager{activity: journal, helper: helper, profiles: filepath.Join(root, "profiles.json"), lifecycle: store, repos: server.RepoState, newSVN: func(string) (client.Client, error) {
		return anchorBatchProbeReader{Client: svn, actual: uri, authority: authority}, nil
	}, log: talk.With("batch-native-restarted"), stateEvery: time.Hour, options: &anchorOptions{}}
	m.options.servers.Store(map[string]bool{record.ServerID: true})
	ctx, cancel = context.WithCancel(t.Context())
	done = make(chan struct{})
	m.running = map[string]anchorConnection{anchorKey(record): {root: point, ctx: ctx, cancel: cancel, done: done}}
	go func() { m.keep(ctx, record); close(done) }()
	waitFor(t, 30*time.Second, "reconnected provider after partial tree turn", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		bridge = m.running[anchorKey(record)].bridge
		return bridge != nil
	})
	if after, err := os.ReadFile(anchorTreePath(point)); err != nil || string(after) != string(beforeRestart) {
		t.Fatal("partial tree was prematurely confirmed", err)
	}
	refresh = &anchorTreeRefresh{}
	waitFor(t, 10*time.Second, "bounded replay after startup observer releases the WC guard", func() bool {
		refresh.next = time.Time{} // Explicit reception retry, not production cadence.
		m.refreshRemoteTree(t.Context(), record, bridge, refresh)
		return refresh.target != nil && refresh.cursor == 64
	})
	for range 4 {
		if refresh.target == nil {
			break
		}
		m.refreshRemoteTree(t.Context(), record, bridge, refresh)
	}
	if refresh.target != nil {
		t.Fatal("remote tree did not finish")
	}
	for _, gone := range []string{"folder/file-02.txt", "folder/file-03.txt"} {
		if _, err := os.Lstat(filepath.Join(point, filepath.FromSlash(gone))); !os.IsNotExist(err) {
			t.Fatal("remote deletion not applied", gone, err)
		}
	}
	for _, rel := range []string{"folder/renamed.txt", "new/new-79.txt", "folder/file-01.txt"} {
		s, err := m.call(t.Context(), "", "file-state", "--root", point, "--rel", rel)
		_, revision, _, valid := parseAnchorRemoteIdentity(s.Identity)
		if err != nil || !s.Partial || !valid || revision != 2 {
			t.Fatal("remote metadata not current", rel, s, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(point, "folder", "file-00.txt")); err != nil || string(got) != "approved bytes" {
		t.Fatal("remote refresh changed adopted local bytes", err)
	}
	if got, err := os.ReadFile(filepath.Join(point, "folder", "file-01.txt")); err != nil || string(got) != "new remote revision" {
		t.Fatal("updated entry delivered wrong revision", string(got), err)
	}
	if err := m.downloadFile(t.Context(), record, "folder/file-01.txt"); err != nil {
		t.Fatal("confirm updated entry adoption", err)
	}
	waitFor(t, 15*time.Second, "new revision local state", func() bool {
		cursor = ""
		if err := m.refreshLocalStates(t.Context(), record, bridge, &cursor); err != nil {
			return false
		}
		s, err := m.call(t.Context(), "", "file-state", "--root", point, "--rel", "folder/file-01.txt")
		return err == nil && s.Local && s.InSync && !s.Partial
	})
	if err := m.releaseFile(t.Context(), record, "folder/file-01.txt"); err != nil {
		t.Fatal("release newer revision", err)
	}
	if got, err := os.ReadFile(filepath.Join(point, "folder", "file-01.txt")); err != nil || string(got) != "new remote revision" {
		t.Fatal("release returned to original seed revision", string(got), err)
	}
	if err := m.waitDownloaded(t.Context(), record, "folder/file-01.txt"); err != nil {
		t.Fatal("read after release not adopted", err)
	}
	// Deleting an adopted local file must remain a missing SVN entry, not an
	// invitation to download it again. Use only this disposable point/repo.
	waitFor(t, 15*time.Second, "adopted file admitted for local deletion", func() bool {
		cursor = ""
		if err := m.refreshLocalStates(t.Context(), record, bridge, &cursor); err != nil {
			return false
		}
		s, err := m.call(t.Context(), "", "file-state", "--root", point, "--rel", "folder/file-01.txt")
		return err == nil && s.Local && s.InSync && !s.Partial
	})
	deletionScanner, err := watcher.NewScanner(watcher.Options{WC: point, StatePath: filepath.Join(root, "delete-manifest.json"), ScanPeriod: 100 * time.Millisecond, DeletedDebounce: 100 * time.Millisecond, RequireSVNMetadata: true})
	if err != nil {
		t.Fatal(err)
	}
	deletionCtx, stopDeletionScanner := context.WithCancel(t.Context())
	deletionEvents := deletionScanner.Start(deletionCtx)
	t.Cleanup(func() {
		stopDeletionScanner()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case _, ok := <-deletionEvents:
				if !ok {
					return
				}
			case <-deadline:
				t.Error("deletion scanner did not stop")
				return
			}
		}
	})
	waitFor(t, 5*time.Second, "local deletion scanner baseline", func() bool { _, known := deletionScanner.WorkingCopySize(); return known })
	if err := os.Remove(filepath.Join(point, "folder", "file-01.txt")); err != nil {
		t.Fatal("delete adopted file", err)
	}
	deleted := false
	waitFor(t, 5*time.Second, "adopted deletion reached watcher", func() bool {
		for {
			select {
			case ev, ok := <-deletionEvents:
				if !ok {
					return deleted
				}
				if ev.Rel == "folder/file-01.txt" && ev.Op == watcher.Deleted {
					deleted = true
				}
			default:
				return deleted
			}
		}
	})
	statuses, err := svn.Status(t.Context(), point, []string{"folder/file-01.txt"})
	if err != nil {
		t.Fatal(err)
	}
	missing := false
	for _, row := range statuses {
		if filepath.ToSlash(row.Path) == "folder/file-01.txt" && row.Item == "missing" {
			missing = true
		}
	}
	if !missing {
		t.Fatal("adopted deletion lost from SVN status", statuses)
	}
	if _, err := adapter.Plan(t.Context(), contract.RepoAnchorPlanPayload{ServerID: "server", RepoID: "repo", Path: "folder", Action: "download"}); !errors.Is(err, ipcserver.ErrAnchorPathMissing) {
		t.Fatal("missing file accepted or classified as retryable", err)
	}
	if _, err := os.Lstat(filepath.Join(point, "folder", "file-01.txt")); !os.IsNotExist(err) {
		t.Fatal("plan restored deliberate deletion", err)
	}
	if revision, err := svn.Revision(t.Context(), uri); err != nil || revision != 2 {
		t.Fatal("plan published deletion", revision, err)
	}
}
