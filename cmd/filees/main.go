package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"

	"filees/pkg/activity"
	"filees/pkg/client"
	"filees/pkg/clientprofile"
	"filees/pkg/clientview"
	"filees/pkg/commit"
	"filees/pkg/config"
	contract "filees/pkg/contract/v1"
	"filees/pkg/detachment"
	"filees/pkg/errmap"
	"filees/pkg/historyexport"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"filees/pkg/provisioning"
	"filees/pkg/recoverykit"
	"filees/pkg/reposupervisor"
	"filees/pkg/runtime"
	"filees/pkg/shout"
	"filees/pkg/sshexec"
	"filees/pkg/talk"
	"filees/pkg/tickets"
	"filees/pkg/whaleclient"
)

var version = "dev"

const (
	daemonActionNone int32 = iota
	daemonActionShutdown
	daemonActionRestart
)

type daemonLifecycle struct {
	cancel context.CancelFunc
	action atomic.Int32
	record func(string)
}

func (lifecycle *daemonLifecycle) Shutdown() {
	if lifecycle.action.CompareAndSwap(daemonActionNone, daemonActionShutdown) {
		if lifecycle.record != nil {
			lifecycle.record("stopping")
		}
		lifecycle.cancel()
	}
}

func (lifecycle *daemonLifecycle) Restart() {
	if lifecycle.action.CompareAndSwap(daemonActionNone, daemonActionRestart) {
		if lifecycle.record != nil {
			lifecycle.record("restarting")
		}
		lifecycle.cancel()
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "gallery-exec" {
		os.Exit(galleryExecMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// Subversion's svn+ssh tunnel (SVN_SSH, pkg/client): FileES's own SSH
	// client, so nothing here needs the system OpenSSH (pkg/sshexec).
	if len(os.Args) > 1 && os.Args[1] == "ssh-exec" {
		os.Exit(sshexec.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if executable, err := os.Executable(); err == nil {
		if err := client.UseSSHTunnelProgram(executable); err != nil {
			fmt.Fprintln(os.Stderr, "filees: svn+ssh stays on the system OpenSSH:", err)
		}
	}
	// Version/help and IPC-only commands remain available for diagnosing a
	// damaged runtime. Any daemon startup prepares native code before clients.
	if len(os.Args) == 1 || os.Args[1] == "daemon" || os.Args[1] == "native-runtime" || os.Args[1] == "native-exec" {
		if err := prepareNativeSVN(); err != nil {
			fmt.Fprintln(os.Stderr, "filees native runtime:", err)
			os.Exit(1)
		}
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "native-exec":
			os.Exit(runNativeHelper(os.Args[2:]))
		case "native-runtime":
			fmt.Fprintln(os.Stdout, nativeSVNPath())
			return
		case "version", "--version":
			fmt.Fprintln(os.Stdout, version)
			return
		case "config-check":
			os.Exit(cmdConfigCheck(os.Args[2:]))
		case "update-channel":
			os.Exit(cmdUpdateChannel(os.Args[2:]))
		case "replace-predecessor":
			os.Exit(cmdReplacePredecessor(os.Args[2:]))
		case "anchor-repair":
			os.Exit(cmdAnchorRepair(os.Args[2:]))
		case "status":
			os.Exit(cmdStatus(os.Args[2:]))
		case "lock":
			os.Exit(cmdLock(os.Args[2:]))
		case "unlock":
			os.Exit(cmdUnlock(os.Args[2:]))
		case "log":
			os.Exit(cmdLog(os.Args[2:]))
		case "shutdown":
			os.Exit(cmdShutdown(os.Args[2:]))
		case "activate-begin":
			os.Exit(cmdActivateBegin(os.Args[2:]))
		case "activate-finish":
			os.Exit(cmdActivateFinish(os.Args[2:]))
		case "activate-resume":
			os.Exit(cmdActivateResume(os.Args[2:]))
		case "recovery":
			os.Exit(cmdRecovery(os.Args[2:]))
		case "daemon":
			// fall through to daemon startup below
		case "help", "--help", "-h":
			printUsage()
			os.Exit(0)
		default:
			fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
			printUsage()
			os.Exit(1)
		}
	}

	runDaemon()
}

func runDaemon() {
	lg := talk.With("filees")

	cfgPath, _ := parseConfigFlag(os.Args[1:])
	if cfgPath == "config.json" && len(os.Args) > 1 && os.Args[1] == "daemon" {
		cfgPath, _ = parseConfigFlag(os.Args[2:])
	}
	repos, err := config.Load(cfgPath)
	if err != nil {
		lg.Errorf("config: %v", err)
		os.Exit(1)
	}
	if len(repos) == 0 {
		lg.Warnf("no repositories configured in %s", cfgPath)
	}
	clientView, err := config.LoadClientView(cfgPath)
	if err != nil {
		lg.Errorf("config client view: %v", err)
		os.Exit(1)
	}

	rootCtx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	ctx, stopWork := context.WithCancel(rootCtx)
	defer stopWork()
	profiles, err := clientprofile.List(clientprofile.DefaultRoot())
	if err != nil {
		lg.Errorf("client profiles: %v", err)
		os.Exit(1)
	}
	detachmentStore, err := detachment.Open(defaultDetachmentPath())
	if err != nil {
		lg.Warnf("server detachments: %v — recently detached servers will not be listed", err)
		detachmentStore = nil
	}
	profiles, forgetFailures := forgetDetachedProfiles(clientprofile.DefaultRoot(), profiles, detachmentStore)
	for _, forgetErr := range forgetFailures {
		lg.Warnf("server detachments: %v", forgetErr)
	}
	clientView = withoutDetachedClientView(clientView, detachmentStore)
	profileEvents := make(chan clientprofile.Profile, 8)
	timeoutEvents := make(chan clientprofile.Profile, 8)
	removedEvents := make(chan string, 8)
	publicShareEvents := make(chan string, 16)

	gate := runtime.NewHostGate(3)
	mtx := runtime.NewRepoMutex()

	// IPC contract server
	ipc := ipcserver.New(ipcserver.DefaultSocketPath())
	ipc.SetVersion(version)
	ipc.SetGalleryExecutable(galleryExecutable())
	if err := ipc.SyncPause().LoadRepoPauses(filepath.Join(clientprofile.DefaultRoot(), "repo-pauses.json")); err != nil {
		lg.Errorf("working-copy pauses: %v", err)
		os.Exit(1)
	}
	lifetime := &runtime.Lifetime{Admission: ipc.OperationAdmission()}
	ctx = runtime.WithLifetime(ctx, lifetime)
	runtime.Go(ctx, func() { maintainNativeSVN(ctx, func(err error) { lg.Warnf("native runtime cleanup: %v", err) }) })
	whaleManager, err := whaleclient.NewManager(whaleclient.DefaultRoot(), profiles)
	if err != nil {
		lg.Errorf("Whale actor: %v", err)
		os.Exit(1)
	}
	whaleManager.EnableSystemSpoolSelection()
	whaleManager.Admission = ipc.OperationAdmission()
	whaleManager.OnChange = func(operation whaleclient.Operation) {
		ipc.Emit(contract.NewEvent("", 0, contract.EvWhaleChanged, operation.LogicalRepoID, projectWhaleOperation(operation)))
	}
	ipc.SetWhaleService(whaleIPCService{manager: whaleManager, daemon: ctx})
	if err := whaleManager.Resume(ctx); err != nil {
		lg.Errorf("Whale actor recovery: %v", err)
		os.Exit(1)
	}
	lifecycle := &daemonLifecycle{cancel: cancel}
	ipc.SetSystemLifecycleService(lifecycle)
	lifecycleStore, err := localrepo.Open(defaultRepositoryLifecyclePath())
	if err != nil {
		lg.Errorf("repository lifecycle: %v", err)
		os.Exit(1)
	}
	if err := configureClientUpdate(ipc, clientView.Update, clientView.UpdateConfigured, version, lifecycleStore); err != nil {
		lg.Errorf("client update: %v", err)
		os.Exit(1)
	}
	// The record of relationships that ended, beside the store of the ones
	// that exist. A failure here must not stop the daemon: nothing else
	// depends on it, and a client that refuses to start because it cannot
	// write a chronology is a worse outcome than a missing chronology.
	ipc.SetDetachmentSource(detachmentSource{store: detachmentStore})
	ipc.SetDemoActivationSource(demoActivationState)
	repos, err = reconcileConfiguredRepositoryLifecycle(lifecycleStore, repos)
	if err != nil {
		lg.Errorf("repository lifecycle migration: %v", err)
		os.Exit(1)
	}
	provisioningStore, err := provisioning.NewStore(defaultRepositoryProvisioningPath())
	if err != nil {
		lg.Errorf("repository provisioning: %v", err)
		os.Exit(1)
	}
	activityJournal, err := activity.Open(defaultActivityJournalPath(), activity.DefaultLimit)
	if err != nil {
		lg.Errorf("recent activity: %v", err)
		os.Exit(1)
	}
	ipc.SetActivitySource(activityJournal)
	sessionID := uuid.NewString()
	var stopMarker sync.Once
	lifecycle.record = func(phase string) {
		write := func() {
			if err := activityJournal.RecordSession(activity.SessionEvent{ID: sessionID, Phase: phase, Version: version}); err != nil {
				lg.Warnf("session journal: %v", err)
			}
		}
		if phase == "started" {
			write()
		} else {
			stopMarker.Do(write)
		}
	}
	lifecycle.record("started")
	provisionedAttachments := make(chan provisionedAttachment, 16)
	provisioner := newDaemonProvisioner(lifecycleStore, provisioningStore, profiles)
	ipc.SetLocalRepositorySource(&localCopyPresentation{store: lifecycleStore, active: func(serverID string) bool {
		return provisioner.ClientID(serverID) != ""
	}})
	provisioner.admission = ipc.OperationAdmission()
	recoveryRegistry := recoverykit.Registry{Root: filepath.Join(filepath.Dir(clientprofile.DefaultRoot()), "recovery")}
	provisioner.recoveryRegistry = recoveryRegistry
	provisioner.attachments = provisionedAttachments
	forgetProfile := func(serverID string) {
		if err := clientprofile.Remove(clientprofile.DefaultRoot(), serverID); err != nil {
			lg.Warnf("forget revoked server %s: %v", serverID, err)
		}
		provisioner.RemoveProfile(serverID)
		whaleManager.RemoveProfile(serverID)
	}
	realmAliases := &realmAliasService{provisioner: provisioner, cache: make(map[string]ownerLabelCache)}
	shareCache := newPublicShareCache()
	realmAliases.shareCache = shareCache
	ipc.SetPublicShareSource(shareCache)
	ipc.SetRealmAliasService(realmAliases)
	ipc.SetRealmGrantService(realmAliases)
	ipc.SetRealmPublicBrandingService(realmAliases)
	ipc.SetGUIBlobService(realmAliases)
	ipc.SetEditingPolicyService(realmAliases)
	ipc.SetPublicShareService(refreshingPublicShareService{delegate: realmAliases, observed: func(string) {
		ipc.Emit(contract.NewEvent("", 0, contract.EvPublicSharesChanged, "", nil))
	}, changed: func(serverID string) {
		select {
		case publicShareEvents <- serverID:
		case <-ctx.Done():
		}
	}})
	ipc.SetUploadChannelService(realmAliases)
	ipc.SetOwnerLabelResolver(realmAliases)
	ipc.SetLockReleaseService(realmAliases)
	lifecycleService := repositoryLifecycleService{store: lifecycleStore, provisioning: provisioningStore, clientID: provisioner.ClientID, onCreate: provisioner.Enqueue, onAttach: func(request attachmentRequest) { provisioner.Enqueue(request.OperationID) }, onRelocate: provisioner.Enqueue, onDetach: provisioner.Detach, onLoadDump: provisioner.Enqueue, onRepair: provisioner.RepairLifecycle, importProgress: provisioner.ImportProgress}
	lifecycleService.localIntentMu = &provisioner.localIntentMu
	lifecycleService.onRetryCreate = provisioner.queueInitialImportRetry
	provisioner.relocationCheck = func(record localrepo.Record) error {
		return ipc.ValidateRelocationAdmission(record.ServerID, record.RepoID, record.RepoURL)
	}
	provisioner.conversionReady = func(record localrepo.Record) bool {
		return ipc.ConversionAuthorityReady(record.ServerID, record.RepoID)
	}
	lifecycleService.anchorAdmissionCtx = ctx
	lifecycleService.anchorAdmissionWaiters = &provisioner.creationWaiters
	lifecycleService.anchorAdmissionCheck = ipc.ValidateAnchorAdmission
	lifecycleService.deleteAdmissionCheck = ipc.ValidateRepositoryDeletion
	lifecycleService.anchorEnabled = func(serverID string) bool {
		return provisioner.anchorEnabled != nil && provisioner.anchorEnabled(serverID)
	}
	ipc.SetRepositoryLifecycleService(lifecycleService)
	history := historyService{root: clientprofile.DefaultRoot(), helper: nativeSVNPath}
	ipc.SetHistoryService(history)
	// The unattached browser reads HEAD with the same profile identity and
	// native helper as history (implementation notes (not distributed)).
	// Previews left by earlier sessions go now, not when someone happens to
	// open the browser again (head_service.go).
	prunePreviews(os.TempDir(), previewLifetime, time.Now())
	ipc.SetHeadService(headService{root: clientprofile.DefaultRoot(), helper: nativeSVNPath})
	// Explorer anchors exist only where the Cloud Files helper is installed
	// next to the daemon (Windows); the precheck being set is the capability.
	// A build tagged nocfapi (the Microsoft Store package) has no anchors at all.
	if anchors := explorerAnchors(ipc, lifecycleStore, provisioner, activityJournal); anchors != nil {
		runtime.Go(ctx, func() { anchors(ctx) })
	}
	// Install all immutable authority/CFAPI hooks before restoring durable work.
	runtime.Go(ctx, func() { provisioner.Run(ctx) })
	// An export must land outside every working copy, so it asks the lifecycle
	// store for the current roots at the moment it begins.
	historyExports := &historyexport.Runner{Journal: defaultHistoryExportPath(), Reader: history.exportReader, Roots: lifecycleService.allRoots, FoldCase: historyExportFoldsCase(), Admission: ipc.OperationAdmission()}
	if err := historyExports.Recover(); err != nil {
		lg.Warnf("history exports recovery: %v", err)
	}
	ipc.SetHistoryExportService(historyExports)
	ipc.SetHistoryDensityService(newHistoryDensityService(defaultHistoryIndexPath(), history.densitySource))
	ipc.SetMobilePairingService(mobilePairingService{provisioner: provisioner})
	ipc.SetServerDetachService(&serverDetachService{local: lifecycleStore, provisioner: provisioner, profileRoot: clientprofile.DefaultRoot(), detachments: detachmentStore, onRemoved: func(serverID string) {
		select {
		case removedEvents <- serverID:
		default:
			// The detachment is durable; the next start honours it anyway.
			lg.Warnf("server %s removed; its background polling stops at the next start", serverID)
		}
	}})
	ipc.SetSessionTimeoutService(sessionTimeoutService{root: clientprofile.DefaultRoot(), provisioner: provisioner, onChange: func(profile clientprofile.Profile) {
		select {
		case timeoutEvents <- profile:
		case <-ctx.Done():
		}
	}})
	ipc.SetRealmRemovalService(realmRemovalClientService{local: lifecycleStore, provisioner: provisioner, profileRoot: clientprofile.DefaultRoot(), registry: recoveryRegistry})
	ipc.SetActivationService(daemonActivationService{onActive: ipc.RegisterActivation, onProfile: func(profile clientprofile.Profile) {
		// Activation has already succeeded at authority before a profile reaches
		// this callback. It is therefore positive evidence of a new relationship,
		// not a cached profile that the older detachment record may suppress.
		if detachmentStore != nil {
			if _, err := detachmentStore.Reattached(profile.ServerID, time.Now()); err != nil {
				lg.Warnf("mark server %s reattached: %v", profile.ServerID, err)
			}
		}
		provisioner.AddProfile(profile)
		whaleManager.AddProfile(profile)
		select {
		case profileEvents <- profile:
		case <-ctx.Done():
		}
	}})
	if clientView.Configured {
		ipc.RegisterActivation(contract.ActivationStatus{ServerID: clientView.ServerID, DisplayName: clientView.DisplayName, ClientRole: clientView.ClientRole})
	}
	if err := ipc.Start(rootCtx); err != nil {
		lg.Warnf("ipc: cannot start contract server: %v — CLI commands will use file fallback", err)
	}
	supervisorDone := make(chan error, 1)
	memorySupervisorDone := make(chan error, 1)
	runtime.Go(ctx, func() {
		err := runDynamicSupervisedRepositories(ctx, repos, clientView, profiles, profileEvents, timeoutEvents, removedEvents, provisionedAttachments, publicShareEvents, ipc, lifecycleStore, detachmentStore, forgetProfile, gate, mtx, activityJournal, realmAliases.ProjectAlias, realmAliases, shareCache, provisioner.StopRepository, provisioner.projectAnchorWorkItem, provisioner.completeAnchorWorkItems)
		supervisorDone <- err
		memorySupervisorDone <- err
	})
	memoryDone := make(chan struct{})
	go func() {
		defer close(memoryDone)
		runMemorySafety(rootCtx, ipc, lifetime, stopWork, memorySupervisorDone, func() { lifecycle.action.CompareAndSwap(daemonActionNone, daemonActionRestart) })
	}()
	if err := <-supervisorDone; err != nil {
		lg.Errorf("repository supervisor: %v", err)
	}
	if runtime.MemoryStopping(ctx) {
		<-memoryDone
	}
	if lifecycle.action.Load() == daemonActionRestart {
		lifecycle.record("restarting")
	} else if ctx.Err() == context.Canceled {
		lifecycle.record("stopping") // Graceful OS stop, not a panic or independent supervisor failure.
	}
	if lifecycle.action.Load() == daemonActionRestart {
		if err := restartCurrentProcess(); err != nil {
			lg.Errorf("restart daemon: %v", err)
		}
	}
	return

}

func reconcileProjectedView(ctx context.Context, supervisor *reposupervisor.Supervisor, ipc *ipcserver.Server, serverID string, view clientview.View, runtimes map[reposupervisor.Key]repoRuntime, lifecycle *localrepo.Store) error {
	applyRealmOwnership(serverID, view, runtimes)
	items := attachedProjection(serverID, view, runtimes)
	if err := supervisor.ApplyWithTransition(ctx, serverID, view.Generation, items, func(item reposupervisor.Desired) {
		if runtime, ok := runtimes[item.Key]; ok {
			runtime.state.SetProjection(item.URL, item.Access)
		}
	}); err != nil {
		return err
	}
	syncProjectionKnowledge(ipc, serverID, view, runtimes, lifecycle)
	return nil
}

// recordSyncFailure classifies and journals a sync-path failure the same way
// commit.Service.recordCommitFailure does: network faults are deferred to the
// connectivity signal (rs.SetConnectivity/sustained-offline handling)
// instead of duplicating it in errors.jsonl, but every other classified
// fault — including the new connection-dropped and session-ended keys —
// reaches errors.jsonl/filees log immediately. A nil sink is safe (errmap.Sink
// treats Emit as a no-op).
func recordSyncFailure(sink *errmap.Sink, lg talk.Logger, what string, err error) {
	entry := errmap.Classify(err)
	if !entry.IsNetwork() {
		sink.Emit(entry)
	}
	lg.Warnf("%s [%s]: %v", what, entry.Code, err)
}

// received, when set, journals what an update brought in; the read-write
// path does the same through commit.Service.RecordUpdate.
func runReadOnlyRepo(ctx context.Context, repo config.Repo, rs *ipcserver.RepoState, cli client.Client, sink *errmap.Sink, lg talk.Logger, received func(context.Context, string), pauses ...*runtime.SyncPause) {
	runReadOnlyRepoWithUpdate(ctx, repo, rs, cli, sink, lg, received, func(ctx context.Context, wc string) (string, error) {
		return cli.Update(ctx, wc)
	}, pauses...)
}

// The live RO pipeline injects its guarded update; lightweight existing
// callers retain the same loop and update behavior without a second client.
func runReadOnlyRepoWithUpdate(ctx context.Context, repo config.Repo, rs *ipcserver.RepoState, cli client.Client, sink *errmap.Sink, lg talk.Logger, received func(context.Context, string), svnUpdate func(context.Context, string) (string, error), pauses ...*runtime.SyncPause) {
	var pause *runtime.SyncPause
	if len(pauses) > 0 {
		pause = pauses[0]
	}
	if !workingCopyMetadataAvailable(repo.LocalPath) {
		markWorkingCopyMissing(rs)
		return
	}
	interval := repo.PollInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	cycleID := uint64(0)
	projectCycle := func(phase string, tickAt, next time.Time) {
		cycle := contract.CycleStatus{ID: cycleID, Phase: phase}
		if !tickAt.IsZero() {
			cycle.LastTickAt = tickAt.UTC().Format(time.RFC3339Nano)
		}
		if !next.IsZero() {
			cycle.NextTickAt = next.UTC().Format(time.RFC3339Nano)
		}
		rs.SetCycle(cycle)
	}
	update := func(tickAt time.Time) bool {
		pullCtx, leave, err := pause.EnterPull(ctx, repo.ID)
		if err != nil {
			return ctx.Err() == nil
		}
		defer leave()
		release, err := runtime.EnterOperation(ctx)
		if err != nil {
			return false
		}
		defer release()
		if !workingCopyMetadataAvailable(repo.LocalPath) {
			markWorkingCopyMissing(rs)
			return false
		}
		cycleID++
		projectCycle(contract.CycleRunning, tickAt, time.Time{})
		rs.SetCurrentOp(stringPtr("update"))
		defer func() {
			rs.SetCurrentOp(nil)
			projectCycle(contract.CycleWaiting, tickAt, tickAt.Add(interval))
		}()
		out, err := svnUpdate(pullCtx, repo.LocalPath)
		if err != nil {
			if errors.Is(err, client.ErrPullPaused) {
				return true
			}
			if commit.IsLocalMutationPending(err) || commit.IsWorkingCopyRecoveryWaiting(err) {
				return true // Local recovery fence, not a lost server connection.
			}
			if ctx.Err() == nil {
				recordSyncFailure(sink, lg, "svn update failed", err)
				if strings.TrimSpace(out) != "" {
					lg.Warnf("svn update output: %s", out)
				}
				rs.SetConnectivity(contract.ConnOffline)
				rs.SetState(contract.StateOffline)
			}
			return true
		}
		rs.SetConnectivity(contract.ConnOnline)
		rs.SetState(contract.StateActive)
		rs.SetLastSyncAt(time.Now())
		if received != nil {
			received(ctx, out)
		}
		scanShoutsAfterUpdate(ctx, cli, repo, rs, lg)
		return true
	}
	rs.SetState(contract.StateActive)
	pauseChanged := pause.Changes()
	wasPaused := pause.Paused(repo.ID)
	if !update(time.Now()) {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	presenceTicker := time.NewTicker(250 * time.Millisecond)
	defer presenceTicker.Stop()
	defer func() { projectCycle(contract.CycleStopped, time.Now(), time.Time{}) }()
	for {
		select {
		case <-ctx.Done():
			rs.SetState(contract.StateStopping)
			return
		case <-pauseChanged:
			pauseChanged = pause.Changes()
			paused := pause.Paused(repo.ID)
			if wasPaused && !paused && !update(time.Now()) {
				return
			}
			wasPaused = paused
		case <-presenceTicker.C:
			if !workingCopyMetadataAvailable(repo.LocalPath) {
				markWorkingCopyMissing(rs)
				return
			}
		case tickAt := <-ticker.C:
			if !update(tickAt) {
				return
			}
		}
	}
}

func stringPtr(value string) *string { return &value }

func scanShoutsAfterUpdate(ctx context.Context, cli client.Client, repo config.Repo, rs *ipcserver.RepoState, lg talk.Logger) {
	logger, ok := cli.(interface {
		Revision(context.Context, string) (int64, error)
		LogMessages(context.Context, string, int64, int64) ([]client.LogMessage, error)
	})
	if !ok {
		return
	}
	local, err := logger.Revision(ctx, repo.LocalPath)
	if err != nil {
		return
	}
	fetch := func(from, to int64) ([]shout.LogEntry, error) {
		entries, err := logger.LogMessages(ctx, repo.LocalPath, from, to)
		if err != nil {
			return nil, err
		}
		out := make([]shout.LogEntry, 0, len(entries))
		for _, entry := range entries {
			out = append(out, shout.LogEntry{Revision: entry.Revision, Message: entry.Message})
		}
		return out, nil
	}
	added, err := shout.Advance(repo.LocalPath, repo.ID, local, fetch, time.Now())
	if err != nil {
		lg.Warnf("shout inbox: %v", err)
		return
	}
	for _, rec := range added {
		rs.EmitEvent(contract.EvNoticeCreated, contract.NoticeCreatedPayload{NoticeID: rec.ID, Title: rec.Title})
	}
}

func wireRepoStatus(svc *commit.Service, rs *ipcserver.RepoState) {
	svc.Tickets = tickets.New()
	// State comes from both signals at once. Returning online used to set
	// active unconditionally, which would silently clear a held publication;
	// offline wins, then held, then active.
	var stateMu sync.Mutex
	offline, held := false, false
	applyState := func() {
		switch {
		case offline:
			rs.SetState(contract.StateOffline)
		case held:
			rs.SetState(contract.StateDegraded)
		default:
			rs.SetState(contract.StateActive)
		}
	}
	svc.OnConnectivity = func(state string) {
		stateMu.Lock()
		defer stateMu.Unlock()
		offline = state == "offline"
		if offline {
			rs.SetConnectivity(contract.ConnOffline)
		} else {
			rs.SetConnectivity(contract.ConnOnline)
		}
		applyState()
	}
	svc.OnPublicationHeld = func(h bool) {
		stateMu.Lock()
		defer stateMu.Unlock()
		held = h
		applyState()
	}
	svc.OnHeadRevision = rs.SetHeadRev
	svc.OnHeadObservation = rs.SetObservedHeadRevision
	svc.OnLastSync = rs.SetLastSyncAt
	svc.OnConflicts = rs.SetConflicts
	svc.OnUnportableNames = func(names []commit.UnportableName) {
		out := make([]contract.UnportableName, 0, len(names))
		for _, name := range names {
			out = append(out, contract.UnportableName{Path: name.Rel, Kind: name.Kind, Detail: name.Detail})
		}
		rs.SetUnportableNames(out)
	}
	svc.OnCurrentOperation = rs.SetCurrentOp
	svc.OnCycle = rs.SetCycle
	svc.OnPublishProgress = rs.SetPublishProgress
	svc.OnReconcileProgress = rs.SetReconcileProgress
	svc.OnWorkingCopyRecovery = rs.SetWorkingCopyRecovery
	rs.SetRecoveryStatsFunc(func() contract.RecoveryStats {
		stats := svc.RecoveryStats()
		return contract.RecoveryStats{CacheResumed: stats.CacheResumed, AlreadyAccepted: stats.AlreadyAccepted, CommitBatches: stats.CommitBatches}
	})
}

// --- helpers shared by subcommands ---

// parseConfigFlag extracts --config <path> from args, returns (cfgPath, remaining).
func parseConfigFlag(args []string) (cfgPath string, rest []string) {
	cfgPath = "config.json"
	for i := 0; i < len(args); i++ {
		if args[i] == "--config" && i+1 < len(args) {
			cfgPath = args[i+1]
			i++
		} else {
			rest = append(rest, args[i])
		}
	}
	return
}

func printUsage() {
	fmt.Println(`usage: filees [command] [--config path] [args...]

commands:
  daemon    start sync daemon (default when no command given)
  config-check  validate configuration without starting the daemon
  update-channel [alpha|beta|stable]  show or persist the update channel; restart required
  version   show client version
  status    show sync state for all configured repos
  lock      lock file(s) in SVN repository
  unlock    release SVN lock on file(s)
  log [N]   show last N error log entries (default 20)
  shutdown  ask the running daemon to stop cleanly
            (a kill loses the watcher manifest; Windows has no SIGTERM)
  activate-begin   create/resume a server-scoped onboarding passport
  activate-finish  read one OTP from stdin and run activation
  activate-resume  resume an OTP-authorized activation with reconnect key
  native-runtime  prepare and print the selected helper path (no daemon start)
  recovery download --kit FILE.fkr --output DIR
            download verified repository archives without an active profile

flags:
  --config path   path to config.json (default: ./config.json)`)
}

// --- daemon-only helpers ---

func intOrDefault(value, fallback int) int {
	if value <= 0 {
		return fallback
	}
	return value
}

func mibOrDefault(value, fallback float64) int64 {
	if value <= 0 {
		value = fallback
	}
	return int64(value * 1024 * 1024)
}

func durationOrDefault(value, fallback time.Duration) time.Duration {
	if value <= 0 {
		return fallback
	}
	return value
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func loadOrCreateUUID(path string) string {
	if data, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(data)); id != "" {
			return id
		}
	}
	id := uuid.New().String()
	_ = os.WriteFile(path, []byte(id+"\n"), 0o644)
	return id
}
