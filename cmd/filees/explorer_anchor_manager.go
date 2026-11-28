//go:build !nocfapi

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filees/pkg/activity"
	"filees/pkg/anchorqueue"
	"filees/pkg/client"
	"filees/pkg/clientprofile"
	"filees/pkg/cloudfiles"
	"filees/pkg/commit"
	contract "filees/pkg/contract/v1"
	"filees/pkg/errcat"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"filees/pkg/talk"
)

// explorerAnchors wires the anchor manager into the IPC server and answers its
// loop, or nil when the Cloud Files helper is not installed next to the daemon.
func explorerAnchors(ipc *ipcserver.Server, lifecycle *localrepo.Store, provisioner *daemonProvisioner, journal *activity.Journal) func(context.Context) {
	// A Windows build with the Cloud Files API attaches partially only as an
	// anchor, helper or not (owner, 2026-09-28): a missing helper makes
	// anchors unavailable, it does not switch to plain sparse copies.
	if runtime.GOOS == "windows" {
		ipc.SetPartialAnchorMode(true)
	}
	anchors := &anchorManager{
		nativeSVN: nativeSVNPath(), profiles: clientprofile.DefaultRoot(),
		lifecycle: lifecycle, repos: ipc.RepoState, log: talk.With("anchor"),
		activity: journal,
		wake:     make(chan struct{}, 1),
		guardChanged: func(repoID string) {
			ipc.Emit(ipc.NewRepoEvent(repoID, contract.EvRepoStateChanged, nil))
		},
		activityChanged: func(repoID string) {
			ipc.Emit(ipc.NewRepoEvent(repoID, contract.EvActivityChanged, nil))
		},
	}
	if runtime.GOOS == "windows" {
		// Refuse even without a compatible helper; never use plain SVN on a
		// durable point merely because its Cloud Files provider is unavailable.
		ipc.SetAnchorDownload(anchors.download)
	}
	cfapi := anchorHelperPath()
	if cfapi == "" {
		return anchors.unavailableRuntime("Cloud Files helper is not installed")
	}
	// FILEES_CFAPI selects a development path, never bypasses the protocol check.
	if err := anchorHelperCompatible(context.Background(), cfapi, version); err != nil {
		talk.With("anchor").Warnf("Explorer anchor helper unavailable: %v", err)
		return anchors.unavailableRuntime(err.Error())
	}
	anchors.helper = cfapi
	anchors.localIntentMu = &provisioner.localIntentMu
	wireAnchorProjection(provisioner, anchors)
	anchors.creationWaiters = &provisioner.creationWaiters
	var records []localrepo.Record
	if lifecycle != nil {
		records = lifecycle.List()
	}
	anchors.options = loadAnchorOptions(filepath.Join(filepath.Dir(clientprofile.DefaultRoot()), "virtual-folders.json"), records...)
	provisioner.anchorEnabled = anchors.virtualEnabled
	ipc.SetVirtualFoldersService(anchors)
	anchors.wireExplorerShortcut(ipc)
	anchors.wireRelease(ipc)
	ipc.SetAnchorConsent(anchors.consent)
	ipc.SetAnchorPrecheck(anchors.precheck)
	provisioner.detachAnchor = anchors.detach
	provisioner.quiesceAnchor = anchors.quiesceRelocation
	provisioner.traceAnchorRelocation = anchors.traceRelocation
	provisioner.anchorChanged = anchors.notifyLifecycle
	wireNativeConversion(provisioner, anchors)
	if provisioner.newConversionEffects != nil {
		ipc.SetWCConversionService(provisioner)
		provisioner.conversionChanged = func(id string) {
			if record, ok := lifecycle.Get(id); ok {
				ipc.Emit(ipc.NewRepoEvent(record.RepoID, contract.EvRepoStateChanged, nil))
			}
		}
	}
	return anchors.run
}

// anchorManager keeps every Explorer anchor of this machine connected
// (native/filees-cfapi, implementation notes (not distributed)).
//
// An anchor is a sparse working copy whose record says Anchor. Once the attach
// lifecycle has made the copy (empty, nothing chosen), the manager registers
// the folder with Windows, seeds it with placeholders named after HEAD, and
// runs the helper's connect for as long as the copy stays attached - across
// daemon restarts, because the record and the Windows registration both
// survive them. A folder whose record is gone or detached is left alone:
// taking a registration down is the detach path's decision, not this loop's.
type anchorManager struct {
	treeWait         map[string]string // runtimeMu; passive diagnostic, not an anchor phase
	fetchDiagnostics atomic.Pointer[anchorFetchTrace]
	registration     registrationEvidence
	helper           string
	nativeSVN        string
	profiles         string
	lifecycle        *localrepo.Store
	repos            func(serverID, repoID string) *ipcserver.RepoState
	log              talk.Logger
	reconcileEvery   time.Duration
	stateEvery       time.Duration
	wake             chan struct{} // bounded lifecycle notification; durable records remain authoritative
	// newSVN builds the client for a server; nil means the activated
	// profile's identity (profileSVN). Tests hand over a local client.
	newSVN                func(serverID string) (client.Client, error)
	localIntentMu         *sync.Mutex
	recoveryAdmission     anchorRecoveryAdmission
	moveWaiters           atomic.Int32  // observers yield to waiting user moves
	creationWaiters       *atomic.Int32 // queued creation also has priority over background ticks
	releaseQueue          *anchorqueue.Store
	releasePlans          anchorReleasePlans
	releaseRunner         anchorqueue.Runner
	releaseQueueActive    atomic.Bool
	releaseQueueJobs      sync.WaitGroup
	releaseQueueLastError string
	activity              *activity.Journal
	activityChanged       func(repoID string)
	guardChanged          func(repoID string)
	options               *anchorOptions
	shellState            string // localIntentMu; registry sweep only when lifecycle paths change
	shellQueue            anchorShellQueue
	shellWaiters          atomic.Int32 // bounded FIFO admission; observers yield, user moves win

	obstructedWork sync.Map // attachment operation -> most recent obstructed native file-remove
	mu             sync.Mutex
	running        map[string]anchorConnection
	damage         map[string]*contract.AnchorDamage
	// damagePublished: the repository state each anchor's damage source was
	// last handed to; a recreated state gets it again.
	damagePublished map[string]*ipcserver.RepoState
	// providerSuspect is closed and replaced when every connected anchor
	// should check its Windows connection now.
	providerSuspect chan struct{}
	runtimeMu       sync.Mutex
	runtimeStatus   map[string]contract.AnchorRuntimeStatus
	treeStatus      map[string]contract.AnchorRuntimeStatus // independent of provider connection retries
	integrityMu     sync.Mutex
	integrityJobs   map[string]*anchorIntegrityJob
}

type anchorConnection struct {
	root        string // lifecycle location captured by keep, not the repository key
	cancel      context.CancelFunc
	done        chan struct{}
	ctx         context.Context
	providerCtx context.Context // ends on helper loss even while keep retries
	bridge      *anchorBridge
	repoURL     string // identity bound when this provider connection is published
}

// anchorHelperPath finds filees-cfapi next to the daemon. FILEES_CFAPI points a
// development build elsewhere. Empty where anchors do not exist.
func anchorHelperPath() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	if helper := strings.TrimSpace(os.Getenv("FILEES_CFAPI")); helper != "" {
		return helper
	}
	executable, err := os.Executable()
	if err != nil {
		return ""
	}
	helper := filepath.Join(filepath.Dir(executable), "filees-cfapi.exe")
	if info, err := os.Stat(helper); err != nil || info.IsDir() {
		return ""
	}
	return helper
}

// cfapiAnswer is the helper's one JSON object.
type cfapiAnswer struct {
	Features    []string      `json:"features"`
	OK          bool          `json:"ok"`
	Detail      string        `json:"detail"`
	Error       string        `json:"error"`
	HResult     string        `json:"hresult"`
	Provider    string        `json:"provider"`
	Ours        bool          `json:"ours"`
	Status      int           `json:"status"`
	Placeholder bool          `json:"placeholder"`
	Directory   bool          `json:"directory"`
	OnDisk      int64         `json:"on_disk"`
	Modified    int64         `json:"modified"`
	Partial     bool          `json:"partial"`
	InSync      bool          `json:"in_sync"`
	Local       bool          `json:"local"`
	USN         string        `json:"usn"`
	Identity    string        `json:"identity"`
	FileID      string        `json:"file_id"`
	Size        *int64        `json:"size"` // nil from older metadata helpers: never release proof
	States      []cfapiAnswer `json:"states"`
}

func (m *anchorManager) call(ctx context.Context, stdin string, args ...string) (cfapiAnswer, error) {
	probe := len(args) >= 3 && args[1] == "--root" &&
		(args[0] == "info" || args[0] == "tree-states" || args[0] == "file-states" || args[0] == "file-state")
	run := func(ctx context.Context) ([]byte, error) {
		command := exec.CommandContext(ctx, m.helper, args...)
		if probe {
			command.WaitDelay = time.Second
		}
		m.registrationTrace(command, args)
		if stdin != "" {
			command.Stdin = strings.NewReader(stdin)
		}
		return command.Output()
	}
	var raw []byte
	var runErr error
	if probe {
		raw, runErr = shortAnchorProbes.run(ctx, args[2], args[0], run)
	} else {
		raw, runErr = run(ctx)
	}
	var answer cfapiAnswer
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &answer); err != nil {
		if runErr != nil {
			return answer, fmt.Errorf("filees-cfapi %s: %w", args[0], runErr)
		}
		return answer, fmt.Errorf("filees-cfapi %s: unreadable answer: %v", args[0], err)
	}
	return answer, nil
}

// Only short metadata readers share these slots. A cancelled caller is not
// evidence that Windows released its child or the inherited pipe handles.
var shortAnchorProbes anchorProbeGate
var errAnchorProbeWaiting = errors.New("waiting for Windows provider metadata")

const anchorProbeLimit = 4

type anchorProbeSlot struct {
	start time.Time
	verb  string
	done  <-chan struct{}
}

type anchorProbeGate struct {
	mu     sync.Mutex
	active map[string]anchorProbeSlot
	change chan struct{}
}

func anchorProbeKey(root string) string {
	return strings.ToLower(filepath.Clean(root))
}

func (g *anchorProbeGate) waiting(root string) (anchorProbeSlot, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	slot, ok := g.active[anchorProbeKey(root)]
	if ok {
		select {
		case <-slot.done:
			return slot, true
		default:
		}
	}
	return anchorProbeSlot{}, false
}

func (g *anchorProbeGate) run(parent context.Context, root, verb string, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	key := anchorProbeKey(root)
	for {
		g.mu.Lock()
		if ctx.Err() != nil {
			g.mu.Unlock()
			return nil, errors.Join(errAnchorProbeWaiting, ctx.Err())
		}
		if g.change == nil {
			g.change = make(chan struct{})
			g.active = make(map[string]anchorProbeSlot)
		}
		if _, busy := g.active[key]; !busy && len(g.active) < anchorProbeLimit {
			g.active[key] = anchorProbeSlot{time.Now(), verb, ctx.Done()}
			g.mu.Unlock()
			break
		}
		changed := g.change
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, errors.Join(errAnchorProbeWaiting, ctx.Err())
		case <-changed:
		}
	}
	type result struct {
		data []byte
		err  error
	}
	out := make(chan result, 1)
	go func() {
		data, err := fn(ctx)
		g.mu.Lock()
		delete(g.active, key)
		close(g.change)
		g.change = make(chan struct{})
		g.mu.Unlock()
		out <- result{data, err}
	}()
	select {
	case r := <-out:
		if ctx.Err() == nil {
			return r.data, r.err
		}
	case <-ctx.Done():
	}
	return nil, errors.Join(errAnchorProbeWaiting, ctx.Err())
}

// precheck is what ipcserver calls before any lifecycle state exists. Windows
// does not nest sync roots: a folder inside Nextcloud or OneDrive cannot be an
// anchor, and saying so here is kinder than a raw error from the filter later.
func (m *anchorManager) precheck(localPath string) error {
	local := filepath.Clean(strings.TrimSpace(localPath))
	if !filepath.IsAbs(local) {
		return errors.New("the anchor folder must be an absolute path")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for probe := local; ; probe = filepath.Dir(probe) {
		if _, err := os.Stat(probe); err == nil {
			answer, err := m.call(ctx, "", "info", "--root", probe)
			if err != nil {
				return err
			}
			if err := anchorProviderRefusal(answer); err != nil {
				return err
			}
			break
		}
		if filepath.Dir(probe) == probe {
			break
		}
	}
	return nil
}

func anchorProviderRefusal(answer cfapiAnswer) error {
	if answer.OK {
		provider := answer.Provider
		if provider == "" {
			provider = "another program"
		}
		return errcat.New("head.anchor_under_provider", map[string]string{"provider": provider}, errors.New("folder is inside an existing synchronisation point"))
	}
	if answer.Error == "sync_root_boundary" {
		return fmt.Errorf("cannot verify synchronised folder boundary: %s", answer.HResult)
	}
	return nil
}

func (m *anchorManager) svn(serverID string) (client.Client, error) {
	if m.newSVN != nil {
		return m.newSVN(serverID)
	}
	return profileSVN(m.profiles, m.nativeSVN, serverID, "svn:anchor:")
}

func anchorKey(record localrepo.Record) string { return record.ServerID + "\x00" + record.RepoID }

// run reconciles until ctx ends: every attached anchor gets one connect.
func (m *anchorManager) run(ctx context.Context) {
	if runtime.GOOS == "windows" && os.Getenv("FILEES_CFAPI_FETCH_TRACE") == "1" && filepath.IsAbs(m.profiles) {
		diagnosticCtx, stop := context.WithCancel(ctx)
		defer stop()
		m.fetchDiagnostics.Store(newAnchorFetchTrace(diagnosticCtx, filepath.Join(filepath.Dir(m.profiles), "cfapi-fetch-trace"), func(err error) { m.log.Warnf("CFAPI fetch trace stopped: %v", err) }))
	}
	defer m.releaseQueueJobs.Wait()
	period := m.reconcileEvery
	if period <= 0 {
		period = 3 * time.Second
	}
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		m.pumpRecoveryAdmission(true)
		m.reconcile(ctx)
		m.reconcileShellQueue(ctx)
		m.reconcileShell(ctx)
		m.tickReleaseQueue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-m.wake:
		}
	}
}

func (m *anchorManager) reconcile(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	wanted := map[string]localrepo.Record{}
	for _, record := range m.lifecycle.List() {
		if m.virtualEnabled(record.ServerID) && record.Anchor && record.State == localrepo.StateAttached && record.RelocationCopyJournal == "" && filepath.IsAbs(record.LocalPath) {
			wanted[anchorKey(record)] = record
		}
	}
	if m.running == nil {
		m.running = map[string]anchorConnection{}
	}
	for key, connection := range m.running {
		// A point can return to attached before its retiring helper finishes.
		// Reap completed connections even when the same repository is wanted:
		// the repository key alone does not prove that its provider is alive.
		select {
		case <-connection.done:
			delete(m.running, key)
			continue
		default:
		}
		record, wantedNow := wanted[key]
		if !wantedNow || connection.ctx.Err() != nil || connection.root != record.LocalPath {
			connection.cancel()
			// Never start the replacement before callbacks and local writers
			// of the old location have drained. The next pass reaps it even if
			// the lifecycle has already completed the move or rolled it back.
			select {
			case <-connection.done:
				delete(m.running, key)
			default:
			}
		}
	}
	for key, record := range wanted {
		m.publishRuntime(record)
		if _, ok := m.running[key]; ok {
			continue
		}
		anchorCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		m.running[key] = anchorConnection{root: record.LocalPath, cancel: stop, done: done, ctx: anchorCtx}
		go func() {
			defer close(done)
			m.keep(anchorCtx, record)
		}()
	}
}

// detach runs after the durable lifecycle fence and before removing metadata.
// Waiting includes fetch/adopt jobs and the connected helper's exit. Windows
// unregisters without fetching: fully hydrated files stay, unhydrated entries
// disappear locally. No SVN deletion is scheduled (owner, 2026-09-28).
func (m *anchorManager) detach(ctx context.Context, record localrepo.Record) error {
	if commit.HasPendingLocalMutation(record.LocalPath) {
		return commit.LocalMutationPendingError(record.LocalPath) // Keep registration, journal and local metadata intact.
	}
	m.mu.Lock()
	connection, active := m.running[anchorKey(record)]
	if active {
		connection.cancel()
	}
	m.mu.Unlock()
	if active {
		select {
		case <-connection.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if !filepath.IsAbs(record.LocalPath) {
		return errors.New("anchor detach requires an absolute folder path")
	}
	if _, err := os.Lstat(record.LocalPath); err != nil {
		if os.IsNotExist(err) {
			return nil // retry after a successful move to the recycle bin
		}
		return err
	}
	info, err := m.call(ctx, "", "info", "--root", record.LocalPath)
	if err != nil {
		return err
	}
	if info.OK && (!info.Ours || !cloudfiles.IsSyncRoot(record.LocalPath)) {
		return errors.New("refusing to unregister a different sync root or provider")
	}
	if !info.OK && !strings.EqualFold(info.HResult, "0x80070186") {
		return fmt.Errorf("inspect Explorer anchor: %s (%s)", info.Error, info.HResult)
	}
	answer, err := m.call(ctx, "", "unregister", "--root", record.LocalPath)
	if err != nil {
		return err
	}
	// ERROR_CLOUD_FILE_NOT_UNDER_SYNC_ROOT: a previous attempt may have
	// unregistered successfully and crashed before metadata cleanup.
	if !answer.OK && !strings.EqualFold(answer.HResult, "0x80070186") {
		return fmt.Errorf("unregister Explorer anchor: %s (%s)", answer.Error, answer.HResult)
	}
	// Windows can skip locked entries during unregister. Do not silently
	// abandon them, strip metadata, or move the folder to the recycle bin.
	return filepath.WalkDir(record.LocalPath, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if cloudfiles.IsPlaceholder(path) || cloudfiles.IsSyncRoot(path) {
			return fmt.Errorf("Explorer placeholder remains after unregister: %s", path)
		}
		if entry.IsDir() && (entry.Name() == ".svn" || entry.Name() == ".filees") {
			return filepath.SkipDir
		}
		return nil
	})
}

// keep holds one anchor: prepare once, then connect, and connect again after a
// pause if the helper ever stops while the anchor is still wanted.
func (m *anchorManager) keep(ctx context.Context, record localrepo.Record) {
	defer m.clearRuntime(record)
	log := talk.With("anchor:" + record.ServerID + "/" + record.RepoID)
	m.publishDamage(record)
	// Unreadable entries stop preparation every time, and each attempt lists
	// the whole tree from the server. While they are there, wait for a repair
	// instead of asking the server again.
	blocked := false
	for ctx.Err() == nil {
		m.setRuntime(record, "preparing", "")
		if blocked && m.inspectDamage(record) > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(anchorDamageRecheck):
			}
			continue
		}
		blocked = false
		if err := m.prepare(ctx, record); err != nil {
			if errors.Is(err, errAnchorProbeWaiting) {
				m.setRuntime(record, "connecting", errAnchorProbeWaiting.Error())
			} else {
				m.setRuntime(record, "failed", err.Error())
				log.Warnf("prepare %s: %v", record.LocalPath, err)
				blocked = m.inspectDamage(record) > 0
			}
		} else {
			streams, providerFinished, err := m.startRegisteredAnchorHelper(ctx, record)
			if err != nil {
				m.setRuntime(record, "failed", err.Error())
				log.Warnf("connect %s: %v", record.LocalPath, err)
			} else {
				m.setRuntime(record, "connecting", "")
				materials := &anchorFetchCache{}
				bridge := &anchorBridge{
					root: record.LocalPath,
					materialize: func(ctx context.Context, identity string) (string, int64, error) {
						return m.materializeTransfer(ctx, record, identity, 0, -1, materials)
					},
					materializePinned: func(ctx context.Context, identity string, revision, size int64) (string, int64, error) {
						return m.materializeTransfer(ctx, record, identity, revision, size, materials)
					},
					readyToAdopt: func(ctx context.Context, identity string, size *int64) (bool, error) {
						return m.hydrationComplete(ctx, record, identity, size)
					},
					adopt: func(ctx context.Context, identity string, revision int64) error {
						return m.adopt(ctx, record, identity, revision)
					},
					received: func(identity string, revision int64, size *int64) {
						if m.repos != nil {
							if rs := m.repos(record.ServerID, record.RepoID); rs != nil {
								rs.NoteAnchorActivity()
							}
						}
						m.recordHydration(record, identity, revision, size)
					},
					guard: newAnchorGuard(log),
					log:   log,
				}
				if m.virtualEnabled(record.ServerID) {
					bridge.retainLocal = true
					bridge.observe = func(ctx context.Context, bridge *anchorBridge) {
						m.observeLocalStates(ctx, record, bridge)
					}
				}
				bridge.guard.changed = func() {
					if m.guardChanged != nil {
						m.guardChanged(record.RepoID)
					}
				}
				closeDelete := m.bindFileDelete(record, bridge, streams)
				m.bindExplorerRename(record, bridge, streams)
				bridge.onConnected = func(providerCtx context.Context) {
					m.setRuntime(record, "ready", "")
					log.Infof("anchor connected at %s", record.LocalPath)
					m.publishDamage(record)
					go watchAnchorDamage(providerCtx, anchorDamageRecheck, anchorDamageRoutine, func() int { return m.inspectDamage(record) })
					go watchAnchorProvider(providerCtx, anchorProviderCheckEvery, m.providerSuspected, func(checkCtx context.Context) (cfapiAnswer, error) {
						return m.call(checkCtx, "", "info", "--root", record.LocalPath)
					}, func() {
						m.setRuntime(record, "failed", "Windows provider connection lost")
						log.Warnf("anchor at %s lost its Windows provider connection - reconnecting", record.LocalPath)
						streams.abort()
					})
					guard := bridge.guard // snapshot source retains no completed fetch queue
					if m.repos != nil {
						if repo := m.repos(record.ServerID, record.RepoID); repo != nil {
							repo.SetAnchorBlocksSource(func() []contract.AnchorDownloadBlock {
								if providerCtx.Err() != nil {
									return nil
								}
								return guard.pending()
							})
						}
					}
					m.mu.Lock()
					connection, ok := m.running[anchorKey(record)]
					if ok && connection.ctx == ctx {
						connection.bridge = bridge
						connection.repoURL = record.RepoURL
						connection.providerCtx = providerCtx
						m.running[anchorKey(record)] = connection
					}
					m.mu.Unlock()
					if ok && connection.ctx == ctx {
						m.recoverConnectedTreeMove(providerCtx, record, bridge)
						m.recoverConnectedFileDelete(providerCtx, record)
						// Release recovery is a provider-lifetime loop, not a one-shot.
						// Complete the receipted tree recovery before entering it.
						m.recoverAnchorRelease(providerCtx, record, bridge)
					}
				}
				err := bridge.serve(ctx, streams)
				materials.close()
				closeDelete()
				m.mu.Lock()
				if connection := m.running[anchorKey(record)]; connection.bridge == bridge {
					connection.bridge = nil
					m.running[anchorKey(record)] = connection
				}
				m.mu.Unlock()
				requestedRepair := providerFinished() // process, bridge jobs and materializations
				if requestedRepair {
					m.setRuntime(record, "preparing", "")
				} else if ctx.Err() == nil {
					detail := "Explorer provider stopped"
					if err != nil {
						detail = err.Error()
					}
					m.setRuntime(record, "failed", detail)
					log.Warnf("anchor at %s went offline: %v", record.LocalPath, err)
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

const anchorProviderCheckEvery = 30 * time.Second

// CF_SYNC_PROVIDER_STATUS is not a boolean. TERMINATED is left behind when
// the provider process dies; it does not represent a live connection. Only
// these documented disconnected states permit reconnection. ERROR, flags and
// unknown values remain fail-closed, alongside ownership and lifetime checks.
func anchorProviderDisconnected(status int) bool {
	return status == 0 || status == 0xc0000001
}

// watchAnchorProvider ends a helper whose connection Windows no longer has.
// Detaching and re-attaching the cloud filter on the volume drops every
// provider connection without telling the provider: the helper keeps running,
// nothing is logged, and opening a placeholder fails until the pair restarts
// (implementation notes (not distributed), section 7). A connected helper
// reports an active provider status; disconnected/terminated twice means the
// connection is gone, and ending the helper lets keep connect again. An
// answer that cannot be read is not evidence either way.
//
// suspect, when not nil, yields a channel that is closed when something else
// has shown the filter was detached (a repair just removed unreadable
// entries). The check then happens at once and one disconnected reading suffices,
// the folders are back in seconds instead of a minute.
func watchAnchorProvider(ctx context.Context, every time.Duration, suspect func() <-chan struct{}, status func(context.Context) (cfapiAnswer, error), lost func()) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	disconnected := 0
	for {
		var prompted <-chan struct{}
		if suspect != nil {
			prompted = suspect()
		}
		needed := 2
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-prompted:
			needed = 1
		}
		answer, err := status(ctx)
		if err != nil || !answer.OK || !answer.Ours || !anchorProviderDisconnected(answer.Status) {
			disconnected = 0
			continue
		}
		if disconnected++; disconnected >= needed {
			if ctx.Err() == nil {
				lost()
			}
			return
		}
	}
}

// anchorSeed is written into .filees once the placeholders are in, so a
// restart connects without seeding the tree again.
type anchorSeed struct {
	Schema   string `json:"schema"`
	Revision int64  `json:"revision"`
	Dirs     int64  `json:"dirs"`
	Files    int64  `json:"files"`
}

const anchorSeedSchema = "filees.anchor-seed/v1"

func anchorSeedPath(root string) string { return filepath.Join(root, ".filees", "anchor-seed.json") }

func (m *anchorManager) prepare(ctx context.Context, record localrepo.Record) error {
	info, err := m.call(ctx, "", "info", "--root", record.LocalPath)
	if err != nil {
		return err
	}
	if info.OK && !info.Ours {
		return fmt.Errorf("%s is registered by %s", record.LocalPath, info.Provider)
	}
	if !info.OK && info.Error == "sync_root_boundary" {
		// An unreadable/corrupt or unrelated registration is not an absent
		// registration. Preserve it for explicit repair; do not claim ownership.
		return fmt.Errorf("cannot verify sync root: %s (%s)", info.Error, info.HResult)
	}
	if commit.HasPendingLocalMutation(record.LocalPath) {
		if !info.OK {
			return fmt.Errorf("local recovery requires its existing FileES registration: %w (provider: %s %s)", commit.LocalMutationPendingError(record.LocalPath), info.Error, info.HResult)
		}
		return nil // Reconnect only; never reseed, rename or replace pending data.
	}
	if !info.OK {
		answer, err := m.call(ctx, "", "register", "--root", record.LocalPath, "--identity", record.ServerID+"\x1f"+record.RepoID)
		if err != nil {
			return err
		}
		if !answer.OK {
			return fmt.Errorf("register: %s %s", answer.Error, answer.HResult)
		}
	}
	// Also refresh already seeded points after an upgrade. Decoration is best
	// effort; an icon failure must not stop registration or file delivery.
	if icon, err := anchorFolderIconPath(); err != nil {
		talk.With("anchor").Warnf("prepare folder icon: %v", err)
	} else if err := markManagedFolder(record.LocalPath, icon); err != nil {
		talk.With("anchor").Warnf("mark anchor folder: %v", err)
	}
	if m.virtualEnabled(record.ServerID) {
		// Shell integration is retryable desired state, not a one-shot icon
		// decoration. Native delivery may continue while FIFO admission waits.
		m.queueShellRegistration(record)
	}
	if _, err := os.Stat(anchorSeedPath(record.LocalPath)); err == nil {
		return nil
	}
	return m.seed(ctx, record)
}

type anchorTreeReader interface {
	Revision(context.Context, string) (int64, error)
	HistoryListTree(context.Context, string, int64, string) (client.HistoryTreeSummary, error)
}

// seed lists HEAD once and creates every folder and file of it as a
// placeholder, parents before children. Nothing is downloaded.
func (m *anchorManager) seed(ctx context.Context, record localrepo.Record) error {
	svn, err := m.svn(record.ServerID)
	if err != nil {
		return err
	}
	reader, ok := svn.(anchorTreeReader)
	if !ok {
		return errors.New("SVN client cannot list the repository tree")
	}
	revision, err := reader.Revision(ctx, record.RepoURL)
	if err != nil {
		return err
	}
	return m.seedTreeAt(ctx, record, reader, revision)
}

// seedAt is used by a conversion whose clean source and local preservation
// plan are already bound to a numeric revision. Never replace that revision
// with HEAD, including a valid empty r0 tree. Registration and root ownership
// must be guarded by the caller; this does not connect a provider or clean up.
func (m *anchorManager) seedAt(ctx context.Context, record localrepo.Record, revision int64) error {
	if revision < 0 {
		return errors.New("conversion seed requires an explicit nonnegative revision")
	}
	svn, err := m.svn(record.ServerID)
	if err != nil {
		return err
	}
	reader, ok := svn.(anchorTreeReader)
	if !ok {
		return errors.New("SVN client cannot list the repository tree")
	}
	return m.seedTreeAt(ctx, record, reader, revision)
}

func (m *anchorManager) seedTreeAt(ctx context.Context, record localrepo.Record, reader anchorTreeReader, revision int64) error {
	if revision < 0 {
		return errors.New("anchor seed revision is invalid")
	}
	dir, err := os.MkdirTemp("", "filees-anchor-plan-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	plan := filepath.Join(dir, "plan.jsonl")
	summary, err := reader.HistoryListTree(ctx, record.RepoURL, revision, plan)
	if err != nil {
		return err
	}
	if summary.Revision != revision || summary.Dirs < 0 || summary.Files < 0 {
		return errors.New("seed listing differs from the bound revision")
	}
	levels := map[string][]int{}
	var validated []anchorRemoteNode
	pathBytes := 0
	var dirs, files int64
	if err := client.EachHistoryTreeNode(plan, func(node client.HistoryTreeNode) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		pathBytes += len(node.Path)
		if err := checkAnchorTreeBudget(len(validated)+1, pathBytes); err != nil {
			return err
		}
		size := node.Size
		if node.Kind == "dir" {
			size = 0
			dirs++
		} else {
			files++
		}
		if _, err := anchorRemoteIdentity(node.Path, revision, size); err != nil {
			return err
		}
		validated = append(validated, anchorRemoteNode{node, node.Path})
		parent := path.Dir(node.Path)
		if parent == "." {
			parent = ""
		}
		levels[parent] = append(levels[parent], len(validated)-1)
		return nil
	}); err != nil {
		return err
	}
	if err := validateAnchorRemoteNodes(validated); err != nil {
		return err
	}
	if dirs != summary.Dirs || files != summary.Files || (revision == 0 && len(validated) != 0) {
		return errors.New("seed listing counts differ from the bound tree")
	}
	parents := make([]string, 0, len(levels))
	for parent := range levels {
		parents = append(parents, parent)
	}
	sort.Slice(parents, func(i, j int) bool {
		di, dj := strings.Count(parents[i], "/"), strings.Count(parents[j], "/")
		if parents[i] == "" || parents[j] == "" {
			return parents[i] == ""
		}
		if di != dj {
			return di < dj
		}
		return parents[i] < parents[j]
	})
	for _, parent := range parents {
		nodes := levels[parent]
		for start := 0; start < len(nodes); start += 4000 {
			end := start + 4000
			if end > len(nodes) {
				end = len(nodes)
			}
			var listing strings.Builder
			for _, index := range nodes[start:end] {
				node := validated[index]
				kind, size := "f", node.Size
				if node.Kind == "dir" {
					kind, size = "d", 0
				}
				listing.WriteString(kind + "\t" + strconv.FormatInt(size, 10) + "\t" + node.Path + "\t" + path.Base(node.Path) + "\n")
			}
			args := []string{"placeholders", "--root", record.LocalPath}
			if parent != "" {
				args = append(args, "--rel", filepath.FromSlash(parent))
			}
			var answer cfapiAnswer
			err := guardAnchorSeedDirectory(record.LocalPath, parent, func() error {
				var callErr error
				answer, callErr = m.call(ctx, listing.String(), args...)
				return callErr
			})
			if err != nil {
				return err
			}
			if !answer.OK {
				return fmt.Errorf("placeholders in %q: %s %s", parent, answer.Error, answer.HResult)
			}
		}
	}
	raw, err := json.Marshal(anchorSeed{Schema: anchorSeedSchema, Revision: revision, Dirs: summary.Dirs, Files: summary.Files})
	if err != nil {
		return err
	}
	return os.WriteFile(anchorSeedPath(record.LocalPath), raw, 0o600)
}

type anchorFileReader interface {
	Revision(context.Context, string) (int64, error)
	HistoryFetchFile(context.Context, string, int64, string) (int64, error)
}

// materialize reads the opened entry's pinned revision into a temporary file.
// Legacy entries use the durable seed revision, never a newly observed HEAD.
// The file is removed later: the helper reads it after the answer.
func (m *anchorManager) materialize(ctx context.Context, record localrepo.Record, identity string) (string, int64, error) {
	return m.materializeAt(ctx, record, identity, 0, -1)
}

func (m *anchorManager) materializeAt(ctx context.Context, record localrepo.Record, identity string, revision, expectedSize int64) (string, int64, error) {
	return m.materializeCached(ctx, record, identity, revision, expectedSize, nil)
}

func (m *anchorManager) materializeCached(ctx context.Context, record localrepo.Record, identity string, revision, expectedSize int64, cache *anchorFetchCache) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if err := m.anchorFetchAuthority(record); err != nil {
		return "", 0, err
	}
	if commit.HasPendingLocalMutation(record.LocalPath) {
		return "", 0, commit.LocalMutationPendingError(record.LocalPath)
	}
	rel, pinned, pinnedSize, ok := parseAnchorRemoteIdentity(identity)
	if !ok {
		return "", 0, fmt.Errorf("unsafe anchor path %q", identity)
	}
	if pinned > 0 {
		if revision > 0 && (revision != pinned || expectedSize != pinnedSize) {
			return "", 0, errors.New("remote entry differs from confirmed revision")
		}
		revision, expectedSize = pinned, pinnedSize
	} else if revision == 0 {
		var err error
		revision, err = readAnchorSeedRevision(record.LocalPath)
		if err != nil {
			return "", 0, err
		}
	}
	svn, err := m.svn(record.ServerID)
	if err != nil {
		return "", 0, err
	}
	reader, ok := svn.(anchorFileReader)
	if !ok {
		return "", 0, errors.New("SVN client cannot read a file at a revision")
	}
	if revision == 0 {
		revision, err = reader.Revision(ctx, record.RepoURL)
		if err != nil {
			return "", 0, err
		}
	}
	if cache != nil {
		file, err := cache.get(ctx, anchorFetchKey{identity: identity, revision: revision, size: expectedSize}, func() (string, error) {
			return materializeAnchorFile(ctx, reader, record.RepoURL, rel, revision, expectedSize)
		})
		if err == nil && commit.HasPendingLocalMutation(record.LocalPath) {
			err = commit.LocalMutationPendingError(record.LocalPath)
		}
		if err == nil {
			err = m.anchorFetchAuthority(record)
		}
		if err == nil {
			err = ctx.Err()
		}
		return file, revision, err
	}
	file, err := materializeAnchorFile(ctx, reader, record.RepoURL, rel, revision, expectedSize)
	if err == nil && commit.HasPendingLocalMutation(record.LocalPath) {
		err = commit.LocalMutationPendingError(record.LocalPath)
	}
	return file, revision, err
}

func readAnchorSeedRevision(root string) (int64, error) {
	raw, err := os.ReadFile(anchorSeedPath(root))
	var seed anchorSeed
	if err != nil || len(raw) > 4096 || json.Unmarshal(raw, &seed) != nil || seed.Schema != anchorSeedSchema || seed.Revision <= 0 {
		return 0, errors.New("legacy remote entry has no confirmed seed revision")
	}
	return seed.Revision, nil
}

func (m *anchorManager) anchorFetchAuthority(record localrepo.Record) error {
	if m.lifecycle == nil {
		return nil
	} // isolated clients; production always has lifecycle
	current, ok := m.lifecycle.Get(record.OperationID)
	if !ok || current.State != localrepo.StateAttached || !current.Anchor ||
		current.RelocationCopyJournal != "" ||
		current.ServerID != record.ServerID || current.RepoID != record.RepoID ||
		current.RepoURL != record.RepoURL || current.LocalPath != record.LocalPath || m.repos == nil {
		return ipcserver.ErrDepthUnavailable
	}
	repo := m.repos(record.ServerID, record.RepoID)
	if repo == nil {
		return ipcserver.ErrDepthUnavailable
	}
	summary := repo.Summary()
	if !summary.Attached || summary.LocalPath != record.LocalPath || summary.URL != record.RepoURL ||
		(summary.Access != "r" && summary.Access != "rw") {
		return ipcserver.ErrDepthUnavailable
	}
	return nil
}

func materializeAnchorFile(ctx context.Context, reader anchorFileReader, repoURL, rel string, revision, expectedSize int64) (string, error) {
	dir, err := os.MkdirTemp("", "filees-anchor-*")
	if err != nil {
		return "", err
	}
	dest := filepath.Join(dir, path.Base(rel))
	size, err := reader.HistoryFetchFile(ctx, headJoin(repoURL, rel), revision, dest)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if expectedSize >= 0 && size != expectedSize {
		_ = os.RemoveAll(dir)
		return "", errors.New("download size differs from confirmed metadata")
	}
	time.AfterFunc(30*time.Minute, func() { _ = os.RemoveAll(dir) })
	return dest, nil
}

// An EOF range (notably a PDF trailer) is not a residency receipt. Ask only
// attribute/CFAPI metadata; do not let SVN read a partial placeholder to find out.
func (m *anchorManager) hydrationComplete(ctx context.Context, record localrepo.Record, identity string, size *int64) (bool, error) {
	rel, _, pinnedSize, ok := parseAnchorRemoteIdentity(identity)
	if !ok || size == nil || *size < 0 || (pinnedSize >= 0 && pinnedSize != *size) {
		return false, nil
	}
	// The existing bounded batch response includes on_disk and directory;
	// legacy single file-state responses do not. One path, no tree scan.
	batch, err := m.call(ctx, rel+"\n", "file-states", "--root", record.LocalPath)
	if err != nil {
		return false, err
	}
	if !batch.OK || len(batch.States) != 1 {
		return false, nil
	}
	return anchorHydrationComplete(batch.States[0], identity, *size), nil
}

func anchorHydrationComplete(answer cfapiAnswer, identity string, size int64) bool {
	return answer.OK && answer.Placeholder && !answer.Directory && !answer.Partial &&
		answer.Identity == identity && answer.Size != nil && *answer.Size == size && answer.OnDisk >= size
}

// adopt takes the opened path into the working copy through its running
// commit service. Right after attach the service may still be starting.
func (m *anchorManager) adopt(ctx context.Context, record localrepo.Record, identity string, revision int64) error {
	rel, _, _, ok := parseAnchorRemoteIdentity(identity)
	if !ok {
		return fmt.Errorf("unsafe anchor path %q", identity)
	}
	var err error
	for attempt := 0; attempt < 30; attempt++ {
		if err = m.verifyAnchorIntegrity(ctx, record, identity, revision); err != nil {
			if !errors.Is(err, commit.ErrLocalStatusBusy) {
				return err
			}
		} else {
			repo := m.repos(record.ServerID, record.RepoID)
			if repo == nil {
				err = errors.New("repository is not registered")
			} else if err = repo.Adopt(ctx, rel, revision); !errors.Is(err, ipcserver.ErrDepthUnavailable) {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return err
}

// cleanAnchorIdentity accepts a repository path as the placeholders were
// created with it: slash-separated, no climb, nothing private.
func cleanAnchorIdentity(identity string) (string, bool) {
	rel := strings.Trim(strings.ReplaceAll(identity, `\`, "/"), "/")
	if rel == "" || strings.ContainsAny(rel, "\x00\t\n") {
		return "", false
	}
	for _, part := range strings.Split(rel, "/") {
		lower := strings.ToLower(part)
		if part == "" || part == "." || part == ".." || lower == ".svn" || lower == ".filees" {
			return "", false
		}
	}
	return rel, true
}
