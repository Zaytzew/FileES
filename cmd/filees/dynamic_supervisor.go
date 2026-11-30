package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"filees/pkg/activity"
	"filees/pkg/client"
	"filees/pkg/clientprofile"
	"filees/pkg/clientview"
	"filees/pkg/commit"
	"filees/pkg/config"
	contract "filees/pkg/contract/v1"
	"filees/pkg/detachment"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"filees/pkg/passport"
	"filees/pkg/reposupervisor"
	"filees/pkg/reservationclient"
	"filees/pkg/runtime"
	"filees/pkg/talk"
)

type projectionUpdate struct {
	serverID, displayName, address, clientID string
	sshPort                                  int
	view                                     clientview.View
	// demoExpiresAt is the demo server's announcement, read beside the view.
	demoExpiresAt string
}

type repositoryDeletionUpdate struct {
	key  reposupervisor.Key
	done chan error
}

type monitorCacheLoad struct {
	view     clientview.View
	exists   bool
	rejected error
}

// loadMonitorCache treats an unreadable projection cache as disposable
// derived state. A hard wire-contract upgrade must still start the monitor so
// it can fetch the new authoritative view; otherwise the old cache prevents
// the very sync that would replace it. Failure to remove the cache remains
// fatal because Sync could not atomically publish over it either.
func loadMonitorCache(path string) (monitorCacheLoad, error) {
	view, exists, err := clientview.CachedOrNone(path)
	if err == nil {
		return monitorCacheLoad{view: view, exists: exists}, nil
	}
	if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
		return monitorCacheLoad{}, fmt.Errorf("discard invalid cached projection after %v: %w", err, removeErr)
	}
	return monitorCacheLoad{rejected: err}, nil
}

func projectedServerDisplayName(beforeProjection string, view clientview.View) string {
	if view.ServerDisplayName != "" {
		return view.ServerDisplayName
	}
	return beforeProjection
}

// publicShareLister is the narrow slice of realmAliasService this file needs:
// one control-plane exchange per owned repo, unrelated to the GUI/IPC
// contract types it also happens to return.
type publicShareLister interface {
	ListPublicShares(ctx context.Context, serverID, repoID string) ([]contract.PublicShareSummary, error)
}

// publicShareCacheSetter is the write side of publicShareCache.
type publicShareCacheSetter interface {
	Set(serverID string, shares []contract.PublicShareSummary)
}

// publicShareRefreshCoordinator serialises aggregate refreshes per server.
// A mutation arriving while a refresh is already in flight is remembered and
// causes one more pass with the newest view; dropping that signal could leave
// the dashboard stale until an unrelated projection generation changes.
type publicShareRefreshCoordinator struct {
	ctx    context.Context
	lister publicShareLister
	cache  publicShareCacheSetter
	ipc    *ipcserver.Server

	mu        sync.Mutex
	running   map[string]bool
	observing map[string]clientview.View
	pending   map[string]clientview.View
	mirrors   map[string]*publicLinksMirror
}

func newPublicShareRefreshCoordinator(ctx context.Context, lister publicShareLister, cache publicShareCacheSetter, ipc *ipcserver.Server) *publicShareRefreshCoordinator {
	return &publicShareRefreshCoordinator{
		ctx: ctx, lister: lister, cache: cache, ipc: ipc,
		running: make(map[string]bool), pending: make(map[string]clientview.View),
		observing: make(map[string]clientview.View),
		mirrors:   make(map[string]*publicLinksMirror),
	}
}

func (coordinator *publicShareRefreshCoordinator) Schedule(serverID string, view clientview.View) {
	coordinator.requestRefresh(serverID, view, true)
}

// Poll joins an existing observation of this scope. It does not refresh the
// cached timestamp and cannot erase an invalidation queued by a mutation.
func (coordinator *publicShareRefreshCoordinator) Poll(serverID string, view clientview.View) {
	coordinator.requestRefresh(serverID, view, false)
}

// The state lane is independent of the service-WC monitor. Use its existing
// ticks only when a fresh observation is due, without a second ticker or a
// redundant read immediately after a view-triggered refresh. An item ACK
// deliberately does not extend the complete inventory's observation time.
func (coordinator *publicShareRefreshCoordinator) PollDue(serverID string, view clientview.View) {
	if cache, ok := coordinator.cache.(interface{ RefreshDue(string) bool }); ok && !cache.RefreshDue(serverID) {
		return
	}
	coordinator.Poll(serverID, view)
}

func (coordinator *publicShareRefreshCoordinator) requestRefresh(serverID string, view clientview.View, invalidate bool) {
	if coordinator == nil || coordinator.lister == nil || coordinator.cache == nil || serverID == "" || view.RealmID == "" {
		return
	}
	coordinator.mu.Lock()
	if coordinator.running[serverID] {
		if !invalidate {
			_, pending := coordinator.pending[serverID]
			if pending || sameReservationView(coordinator.observing[serverID], view) {
				coordinator.mu.Unlock()
				return
			}
		}
		coordinator.pending[serverID] = view
		coordinator.mu.Unlock()
		return
	}
	coordinator.running[serverID] = true
	coordinator.observing[serverID] = view
	coordinator.mu.Unlock()
	runtime.Go(coordinator.ctx, func() { coordinator.run(serverID, view) })
}

func (coordinator *publicShareRefreshCoordinator) run(serverID string, view clientview.View) {
	coordinator.mu.Lock()
	mirror := coordinator.mirrors[serverID]
	if mirror == nil {
		mirror = &publicLinksMirror{}
		coordinator.mirrors[serverID] = mirror
	}
	coordinator.mu.Unlock()
	for {
		refreshPublicShares(coordinator.ctx, coordinator.lister, coordinator.cache, coordinator.ipc, serverID, view, mirror)
		coordinator.mu.Lock()
		next, rerun := coordinator.pending[serverID]
		if rerun {
			delete(coordinator.pending, serverID)
			coordinator.observing[serverID] = next
			coordinator.mu.Unlock()
			view = next
			continue
		}
		delete(coordinator.running, serverID)
		delete(coordinator.observing, serverID)
		coordinator.mu.Unlock()
		return
	}
}

// refreshPublicShares aggregates every publicly-shared channel this realm
// owns on serverID and republishes the result into cache, then notifies any
// listening GUI. It runs off the same cadence as the server's projection
// sync (clientview.Monitor's configured interval) — piggybacked onto an
// already-throttled, already-scheduled poll instead of a new ticker, so it
// uses one differential read on capable servers. Legacy servers retain the
// per-repository fallback. Called from a bounded-lifetime goroutine, never
// from the supervisor's select loop. Own canonical mutation receipts update
// the mirror directly and do not schedule a redundant refresh.
func refreshPublicShares(ctx context.Context, lister publicShareLister, cache publicShareCacheSetter, ipc *ipcserver.Server, serverID string, view clientview.View, mirrors ...*publicLinksMirror) {
	if lister == nil || cache == nil || view.RealmID == "" || ctx.Err() != nil {
		return
	}
	listingCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	scoped, hasScoped := cache.(interface {
		BeginRefresh(string) uint64
		EndRefresh(string, uint64)
		CompleteRefresh(string, uint64, []contract.PublicShareSummary, []string)
	})
	var epoch uint64
	if hasScoped {
		epoch = scoped.BeginRefresh(serverID)
		if ipc != nil {
			ipc.Emit(contract.NewEvent("", 0, contract.EvPublicSharesChanged, "", nil))
		}
		defer func() {
			scoped.EndRefresh(serverID, epoch)
			if ipc != nil && ctx.Err() == nil {
				ipc.Emit(contract.NewEvent("", 0, contract.EvPublicSharesChanged, "", nil))
			}
		}()
	}
	if hasScoped && len(mirrors) > 0 && refreshPublicLinksState(listingCtx, lister, cache, serverID, view, epoch, mirrors[0]) {
		return
	}
	shares := make([]contract.PublicShareSummary, 0, len(view.Repositories))
	var failed []string
	for _, repo := range view.Repositories {
		if repo.OwnerRealmID != view.RealmID || repo.State != "active" {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		listed, err := lister.ListPublicShares(listingCtx, serverID, repo.RepoID)
		// Shutdown/profile removal cancels the entire aggregate. Do not publish
		// a partial result as an outage or overwrite the last complete view.
		// The local listing deadline remains an ordinary, visible failure.
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failed = append(failed, repo.RepoID)
			talk.With("public-shares:"+serverID).Warnf("aggregate listing failed for repo %s: %v", repo.RepoID, err)
			continue
		}
		for _, share := range listed {
			share.ServerID = serverID
			share.RepoID = repo.RepoID
			share.RepoDisplayName = repo.DisplayName
			shares = append(shares, share)
		}
	}
	if ctx.Err() != nil {
		return
	}
	if hasScoped {
		scoped.CompleteRefresh(serverID, epoch, shares, failed)
	} else if partial, ok := cache.(interface {
		SetPartial(string, []contract.PublicShareSummary, []string)
	}); ok {
		partial.SetPartial(serverID, shares, failed)
	} else if len(failed) == 0 {
		cache.Set(serverID, shares)
	}
	if ipc != nil && !hasScoped {
		ipc.Emit(contract.NewEvent("", 0, contract.EvPublicSharesChanged, "", nil))
	}
}

type serviceProjectionUpdater struct {
	client  client.Client
	url     string
	prepare func(context.Context, string) error
}

func (updater serviceProjectionUpdater) Update(ctx context.Context, workingCopy string) (string, error) {
	if _, err := os.Stat(filepath.Join(workingCopy, ".svn")); err == nil {
		if updater.prepare != nil {
			if err := updater.prepare(ctx, workingCopy); err != nil {
				return "", err
			}
		}
		return updater.client.Update(ctx, workingCopy)
	}
	if err := os.MkdirAll(filepath.Dir(workingCopy), 0o700); err != nil {
		return "", err
	}
	out, err := updater.client.Checkout(ctx, updater.url, workingCopy)
	if err == nil && updater.prepare != nil {
		err = updater.prepare(ctx, workingCopy)
	}
	return out, err
}

// Cleanup satisfies clientview.Cleaner so a service working copy left locked by
// an interrupted operation can be released and the sync retried.
//
// Without it the wrapper exposed only Update, the type assertion in
// clientview.Sync failed silently, and the release added in r786 never ran once
// in production - the lock simply reappeared every cycle and the interface went
// on reporting the server as unreachable. An optional interface is only
// optional for implementations that genuinely cannot satisfy it; this one wraps
// a client that has always had Cleanup.
func (updater serviceProjectionUpdater) Cleanup(ctx context.Context, workingCopy string) (string, error) {
	if updater.prepare != nil {
		if err := updater.prepare(ctx, workingCopy); err != nil {
			return "", err
		}
	}
	return updater.client.Cleanup(ctx, workingCopy)
}

func runDynamicSupervisedRepositories(ctx context.Context, repos []config.Repo, activation config.ClientView, profiles []clientprofile.Profile, profileEvents <-chan clientprofile.Profile, timeoutEvents <-chan clientprofile.Profile, removedEvents <-chan string, attachmentEvents chan provisionedAttachment, publicShareEvents <-chan string, ipc *ipcserver.Server, lifecycle *localrepo.Store, detachments *detachment.Store, forgetProfile func(string), gate runtime.Gate, mutex runtime.RepoMutex, activityJournal *activity.Journal, projectRealmAlias func(serverID, realmID, projected string) string, shareLister publicShareLister, shareCache publicShareCacheSetter, stopProvisioning func(context.Context, string, string) error, projectWorkItem func(context.Context, config.Repo, client.ProjectionRemoval) error, completeWorkItems func(context.Context, config.Repo) error) error {
	// One recorder for every server this supervisor watches: the view lane is
	// per server and so is its age.
	alerts := &serverAlertSources{}
	ipc.SetServerNoticeSource(alerts)
	freshness := newViewFreshness(nil)
	// One publisher per server, registered when its monitor starts, so any
	// source of freshness can push the snapshot without rebuilding the record.
	freshnessPublishers := map[string]func(){}
	var freshnessMu sync.Mutex
	monitorCancels := map[string]context.CancelFunc{}
	var monitorMu sync.Mutex
	stopMonitor := func(serverID string) {
		monitorMu.Lock()
		cancel := monitorCancels[serverID]
		monitorMu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	detachedEvents := make(chan string, 2*(len(profiles)+1))
	reservationRefreshes := newReservationProjectionCoordinator(ctx, ipc)
	ipc.SetServerCapacitySource(func(serverID string) *contract.StorageCapacityStatus {
		profile, ok := reservationRefreshes.Profile(serverID)
		if !ok {
			return &contract.StorageCapacityStatus{State: "unknown"}
		}
		return reservationclient.LoadServerCapacity(reservationclient.ServerStatePath(profile.CachePath), serverID, time.Now())
	})
	reservationRefreshes.onServerDisplayName = ipc.SetBrokerServerDisplayName
	repositoryDeletions := make(chan repositoryDeletionUpdate, 16)
	reservationRefreshes.lifecycle = lifecycle
	reservationRefreshes.onRepositoryDeleted = func(callCtx context.Context, key reposupervisor.Key) error {
		event := repositoryDeletionUpdate{key: key, done: make(chan error, 1)}
		select {
		case repositoryDeletions <- event:
		case <-callCtx.Done():
			return callCtx.Err()
		}
		select {
		case err := <-event.done:
			return err
		case <-callCtx.Done():
			return callCtx.Err()
		}
	}
	// The state lane already talks to the server on a rhythm driven by real
	// work, so what the server says about producing our view arrives with it
	// rather than on a schedule of its own.
	reservationRefreshes.onDetached = func(serverID string, detached bool) {
		freshness.Detached(serverID, detached)
		if detached {
			stopMonitor(serverID)
			select {
			case detachedEvents <- serverID:
			case <-ctx.Done():
			}
		}
		freshnessMu.Lock()
		publish := freshnessPublishers[serverID]
		freshnessMu.Unlock()
		if publish != nil {
			publish()
		}
		if scoped, ok := shareCache.(interface{ SetDetached(string, bool) }); ok {
			scoped.SetDetached(serverID, detached)
		}
		// The durable half. freshness.Detached is a flag describing the server
		// right now and dies with the process; this is the moment, and it has
		// to outlive a daemon restart or a forty-eight hour lifetime measured
		// from it is not a lifetime at all.
		//
		// Both edges are handled here rather than in the coordinator: this is
		// the only place that can see the local working copies as well, and
		// where those files are is what the reader will actually want.
		if detachments == nil {
			if detached && forgetProfile != nil {
				forgetProfile(serverID)
			}
			return
		}
		if !detached {
			// Only a genuinely successful refresh reaches this edge, which is
			// the one piece of evidence that the client is one of the
			// server's own again. A transient failure never gets here, so it
			// cannot quietly erase a detachment that still stands.
			_, _ = detachments.Reattached(serverID, time.Now())
			return
		}
		profile, _ := reservationRefreshes.Profile(serverID)
		noticedAt := time.Now()
		_, _ = detachments.RecordFirstNoticed(detachment.Record{
			ServerID: serverID, DisplayName: profile.DisplayName, Address: profile.Address,
			Cause: refusedProfileCause(profile, noticedAt), At: noticedAt,
			WorkingCopies: workingCopiesOf(lifecycle, serverID),
		})
		if forgetProfile != nil {
			forgetProfile(serverID)
		}
	}
	reservationRefreshes.onServerViewProduced = func(serverID string, generation int64, producedAt time.Time) {
		freshness.Produced(serverID, generation, producedAt)
		freshnessMu.Lock()
		publish := freshnessPublishers[serverID]
		freshnessMu.Unlock()
		if publish != nil {
			publish()
		}
	}
	defer reservationRefreshes.Close()
	runtimes := make(map[reposupervisor.Key]repoRuntime, len(repos))
	byServer := make(map[string][]reposupervisor.Desired)
	timeouts := make(map[string]time.Duration, len(profiles))
	for _, profile := range profiles {
		timeouts[profile.ServerID] = profile.SVNTimeout()
	}
	for _, repo := range repos {
		if repo.Purpose == clientview.PurposeUploadShelf {
			// Sparse shelves are local storage for explicit fetches, not
			// supervised repositories. Never start an update/commit loop.
			continue
		}
		key := reposupervisor.Key{ServerID: repo.ServerID, RepoID: repo.ID}
		if repo.SessionTimeout <= 0 {
			repo.SessionTimeout = timeouts[repo.ServerID]
		}
		state := ipc.RegisterRepoAccess(repo.ID, repo.RepoURL, repo.LocalPath, repo.ServerID, repo.Access)
		runtimes[key] = repoRuntime{config: repo, state: state}
		byServer[repo.ServerID] = append(byServer[repo.ServerID], reposupervisor.Desired{Key: key, Access: repo.Access, State: "active", URL: repo.RepoURL, DisplayName: repo.ID, SessionTimeout: repo.SessionTimeout})
	}
	deps := readWriteDependencies{gate: gate, mutex: mutex, ipc: ipc, activity: activityJournal, reservations: reservationRefreshes}
	deps.anchorMergeRevision = func(repo config.Repo) (int64, error) {
		for _, record := range lifecycle.List() {
			if record.Anchor && record.State == localrepo.StateAttached && record.ServerID == repo.ServerID && record.RepoID == repo.ID && record.RepoURL == repo.RepoURL && record.LocalPath == repo.LocalPath {
				return anchorMergeBoundRevision(record)
			}
		}
		return 0, errors.New("virtual folder merge lifecycle unavailable")
	}
	deps.canonicalRebuild = canonicalRecoveryLifecycle(ctx, attachmentEvents, recoverCanonicalWorkingCopy)
	deps.anchorProjection = func(repo config.Repo, operation func(commit.AnchorProjectionSnapshot) error) error {
		for _, record := range lifecycle.List() {
			if record.Anchor && record.State == localrepo.StateAttached && record.ServerID == repo.ServerID && record.RepoID == repo.ID && record.RepoURL == repo.RepoURL && record.LocalPath == repo.LocalPath {
				return withAnchorProjectionBoundTree(record, operation)
			}
		}
		return errors.New("received directory lifecycle unavailable")
	}
	deps.pathOwnership = reservationRefreshes.Ownership
	deps.heartbeatOwnership = reservationRefreshes.HeartbeatOwnership
	deps.passportBackend = func(repo config.Repo, svn client.Client) (passport.Backend, error) {
		return newControlPassportBackend(repo, svn, reservationRefreshes.Profile)
	}
	starter := &daemonRepoStarter{preparePublicationLocation: func(repo config.Repo) error { return finishPublicationRelocation(lifecycle, repo) }, pause: ipc.SyncPause(), daemonCtx: ctx, repos: runtimes, newSVN: func(repo config.Repo) client.Client {
		timeout := repo.SessionTimeout
		if timeout <= 0 {
			timeout = clientprofile.DefaultSessionTimeout
		}
		var projectionRemove func(context.Context, client.ProjectionRemoval) error
		var projectionComplete func(context.Context, string) error
		if repo.Anchor {
			projectionRemove = func(ctx context.Context, request client.ProjectionRemoval) error {
				if projectWorkItem == nil {
					return errors.New("CFAPI projection coordinator is unavailable")
				}
				return projectWorkItem(ctx, repo, request)
			}
			projectionComplete = func(ctx context.Context, wc string) error {
				if completeWorkItems == nil {
					return errors.New("CFAPI projection coordinator is unavailable")
				}
				if !strings.EqualFold(filepath.Clean(wc), filepath.Clean(repo.LocalPath)) {
					return errors.New("projection completion root differs")
				}
				return completeWorkItems(ctx, repo)
			}
		}
		return client.New(client.Options{ProjectionRemove: projectionRemove, ProjectionComplete: projectionComplete, BeginMutation: func() func() {
			return reservationRefreshes.BeginMutation(reposupervisor.Key{ServerID: repo.ServerID, RepoID: repo.ID})
		}, SvnPath: "svn", NativeSVNPath: nativeSVNPath(), Timeout: timeout, LogScope: "svn:" + repo.ID, SSHIdentityFile: repo.SSHIdentityFile, SSHKnownHosts: repo.SSHKnownHosts, SSHHostName: repo.SSHHostName, SSHPort: repo.SSHPort})
	}, reservations: reservationRefreshes, activity: activityJournal, ipc: ipc}
	starter.startReadWrite = func(lifecycle context.Context, runtimeRepo repoRuntime, svn client.Client, desired reposupervisor.Desired) (reposupervisor.Instance, error) {
		return startReadWrite(lifecycle, runtimeRepo, svn, desired, deps)
	}
	supervisor, err := reposupervisor.New(starter, nil)
	if err != nil {
		return err
	}
	updates := make(chan projectionUpdate, 16)
	// Monitor's output channel carries only changed server generations. Local
	// durable state can change while that generation stays still, so successful
	// unchanged polls need a lightweight local-overlay projection as well.
	syncs := make(chan projectionUpdate, 16)
	monitored := make(map[string]bool)
	currentViews := make(map[string]clientview.View)
	shareRefreshes := newPublicShareRefreshCoordinator(ctx, shareLister, shareCache, ipc)
	reservationRefreshes.onStatePoll = shareRefreshes.PollDue
	startMonitor := func(serverID, displayName, address, clientID, identityFile, knownHosts string, sshPort int, serviceURL string, syncConfig clientview.SyncConfig, interval, timeout time.Duration, resumeCached bool) error {
		if timeout <= 0 {
			timeout = clientprofile.DefaultSessionTimeout
		}
		if monitored[serverID] {
			return nil
		}
		// A demo whose announced end has passed is over on the server too: the
		// realm is removed and every key this client holds is refused. Dialling
		// anyway costs an OpenSSH penalty for the whole source address (seam
		// register D3), which lands on everyone behind the same NAT - including
		// the next person activating a demo. The deadline stays presentation
		// everywhere else; here it is the one thing known locally that makes
		// the call pointless before it is made.
		if demoDeadlinePassed(syncConfig, time.Now()) {
			talk.With("projection:"+serverID).Infof("demo ended on %s; not contacting the server until this client is activated again", serverID)
			reservationRefreshes.detectDetached(serverID, errDemoEnded)
			return nil
		}
		if tracked, ok := shareCache.(interface{ Track(string) }); ok {
			if bound, ok := shareCache.(interface {
				Bind(string, string, string, int, string)
			}); ok {
				bound.Bind(serverID, clientID, address, sshPort, syncConfig.CachePath+".public-shares.json")
			}
			tracked.Track(serverID)
		}
		monitorCtx, cancelMonitor := context.WithCancel(ctx)
		observeGallery := ipc.BeginGalleryWatch(monitorCtx, serverID)
		monitorMu.Lock()
		monitorCancels[serverID] = cancelMonitor
		monitorMu.Unlock()
		cache, err := loadMonitorCache(syncConfig.CachePath)
		if err != nil {
			cancelMonitor()
			return fmt.Errorf("load cached projection: %w", err)
		}
		if cache.rejected != nil {
			talk.With("projection:"+serverID).Warnf("discard invalid cached projection and fetch current view: %v", cache.rejected)
		}
		cached, exists := cache.view, cache.exists
		if state, ok, err := reservationclient.LoadServerState(reservationclient.ServerStatePath(syncConfig.CachePath), serverID); err != nil {
			talk.With("state:"+serverID).Warnf("cannot restore broker metadata: %v", err)
		} else if ok {
			ipc.SetBrokerServerDisplayName(serverID, state.ServerDisplayName)
		}
		currentDisplayName := displayName
		if exists {
			currentDisplayName = projectedServerDisplayName(currentDisplayName, cached)
		}
		var displayNameMu sync.RWMutex
		setDisplayName := func(view clientview.View) {
			displayNameMu.Lock()
			currentDisplayName = projectedServerDisplayName(currentDisplayName, view)
			displayNameMu.Unlock()
		}
		displayNameNow := func() string {
			displayNameMu.RLock()
			defer displayNameMu.RUnlock()
			return currentDisplayName
		}
		if exists {
			currentViews[serverID] = cached
			if resumeCached {
				applyRealmOwnership(serverID, cached, runtimes)
				desired := attachedProjection(serverID, cached, runtimes)
				if err := supervisor.ApplyLocalAttachment(ctx, serverID, cached.Generation, desired, func(item reposupervisor.Desired) {
					if runtime, ok := runtimes[item.Key]; ok {
						runtime.state.SetProjection(item.URL, item.Access)
					}
				}); err != nil {
					cancelMonitor()
					return fmt.Errorf("resume cached projection: %w", err)
				}
				syncProjectionKnowledge(ipc, serverID, cached, runtimes, lifecycle)
			} else if err := reconcileProjectedView(ctx, supervisor, ipc, serverID, cached, runtimes, lifecycle); err != nil {
				cancelMonitor()
				return fmt.Errorf("apply cached projection: %w", err)
			}
			reservationRefreshes.UpdateView(serverID, cached)
			// Monitor emits only a newer generation. Seed the aggregate from the
			// already-validated cache as well, otherwise a quiet server leaves E1
			// empty for the daemon's entire lifetime.
			shareRefreshes.Schedule(serverID, cached)
		}
		monitored[serverID] = true
		clientRole := "normal"
		canCreate := false
		if exists {
			clientRole = cached.ClientRole
			canCreate = cached.CanCreateRepositories()
		}
		ready, pendingRequired := false, 0
		if exists {
			ready, pendingRequired = repositoryReadiness(serverID, cached, runtimes)
		}
		realmID := ""
		if exists {
			realmID = cached.RealmID
		}
		realmAlias := ""
		if exists {
			realmAlias = cached.RealmAlias
		}
		if projectRealmAlias != nil {
			realmAlias = projectRealmAlias(serverID, realmID, realmAlias)
		}
		ipc.RegisterActivation(freshness.Apply(contract.ActivationStatus{ServerID: serverID, DisplayName: displayNameNow(), ClientRole: clientRole, RealmID: realmID, RealmAlias: realmAlias, Address: address, ClientID: clientID, SSHPort: sshPort, CanCreateRepositories: canCreate, RepositoriesReady: ready, PendingRequiredRepos: pendingRequired, SessionTimeoutMin: int(timeout / time.Minute), DemoExpiresAt: demoExpiresAt(syncConfig)}))
		svn := client.New(client.Options{SvnPath: "svn", NativeSVNPath: nativeSVNPath(), Timeout: timeout, LogScope: "svn:projection:" + serverID, SSHIdentityFile: identityFile, SSHKnownHosts: knownHosts, SSHPort: sshPort, SSHHostName: address})
		alertView := func(clientview.View) {}
		if reader, ok := svn.(alertReader); ok {
			alertView = alerts.start(monitorCtx, reader, serverID, clientID, serviceURL, syncConfig.CachePath)
		}
		if exists {
			alertView(cached)
		}
		var updater clientview.Updater = svn
		if serviceURL != "" {
			updater = serviceProjectionUpdater{client: svn, url: serviceURL, prepare: serviceWCPreparation(svn, serverID, clientID, serviceURL)}
		}
		// Recording a sync outcome is useless unless it reaches the snapshot,
		// and only this closure does that. Both handlers below must call it:
		// an unpublished failure is exactly the log-line-and-nothing-else that
		// left a ten-day-old projection looking current.
		publishFreshness := func() {
			ipc.SetActivationFreshness(freshness.Apply(contract.ActivationStatus{ServerID: serverID}))
		}
		freshnessMu.Lock()
		freshnessPublishers[serverID] = publishFreshness
		freshnessMu.Unlock()
		views := clientview.Monitor(monitorCtx, updater, clientview.MonitorConfig{Sync: syncConfig, Interval: interval, OnError: func(err error) {
			observeGallery("", "", "unavailable", nil, nil)
			if isDetachedClient(err) {
				// The view and reservation commands use the same client proof.
				// One authoritative refusal ends both retry loops; activation is
				// the only event that may resume them.
				reservationRefreshes.detectDetached(serverID, err)
				return
			}
			freshness.Failed(serverID, err)
			publishFreshness()
			talk.With("projection:"+serverID).Warnf("sync failed: %v", err)
		}, OnSync: func(view clientview.View) {
			dir := filepath.Dir(filepath.Join(syncConfig.WorkingCopy, syncConfig.RelativeViewPath))
			state, reader, index := clientview.ObserveGallery(dir)
			observeGallery(view.ClientID, view.RealmID, state, reader, index)
			alertView(view)
			// Every successful sync, not only one that brought a new
			// generation: a quiet server that changes nothing must not look
			// like a server that has stopped answering.
			setDisplayName(view)
			freshness.Synced(serverID, view)
			publishFreshness()
			select {
			case syncs <- projectionUpdate{serverID: serverID, view: view}:
			case <-monitorCtx.Done():
			}
		}})
		runtime.Go(ctx, func() {
			for view := range views {
				select {
				case updates <- projectionUpdate{serverID: serverID, displayName: displayNameNow(), address: address, clientID: clientID, sshPort: sshPort, view: view, demoExpiresAt: demoExpiresAt(syncConfig)}:
				case <-ctx.Done():
					return
				}
			}
		})
		return nil
	}
	startProfile := func(profile clientprofile.Profile, activationEvent bool) error {
		wasMonitored := monitored[profile.ServerID]
		if activationEvent {
			reservationRefreshes.Resume(profile.ServerID)
		}
		resumeCached := activationEvent && wasMonitored
		if resumeCached {
			// Activation may replace the key and transport paths even when the
			// previous profile had not yet observed its own revocation. Never
			// leave a live monitor bound to the old credential.
			stopMonitor(profile.ServerID)
			monitored[profile.ServerID] = false
		}
		reservationRefreshes.UpdateProfile(profile)
		return startMonitor(profile.ServerID, profile.DisplayName, profile.Address, profile.ClientID, profile.IdentityFile, profile.KnownHosts, profile.SSHPort, profile.ServiceURL, clientview.SyncConfig{WorkingCopy: profile.ServiceWC, RelativeViewPath: profile.RelativeViewPath, CachePath: profile.CachePath}, profile.PollInterval, profile.SVNTimeout(), resumeCached)
	}
	for _, profile := range profiles {
		if err := startProfile(profile, false); err != nil {
			talk.With("projection:"+profile.ServerID).Errorf("restore profile: %v", err)
		}
	}
	if projection := activation.Projection; projection != nil && !monitored[activation.ServerID] {
		if err := startMonitor(activation.ServerID, activation.DisplayName, "", "", activation.IdentityFile, activation.KnownHosts, 0, "", clientview.SyncConfig{WorkingCopy: projection.WorkingCopy, RelativeViewPath: projection.RelativeViewPath, CachePath: projection.CachePath}, projection.Interval, 0, false); err != nil {
			talk.With("projection:"+activation.ServerID).Errorf("start configured monitor: %v", err)
		}
	}
	servers := make([]string, 0, len(byServer))
	for serverID := range byServer {
		servers = append(servers, serverID)
	}
	sort.Strings(servers)
	for _, serverID := range servers {
		// Keep the dormant runtimes so an explicit activation can reconcile and
		// resume the existing working copies, but never start their transports
		// merely because local lifecycle records survived a daemon restart.
		if !serverMayStart(serverID, detachments) {
			continue
		}
		if monitored[serverID] {
			continue
		}
		if err := supervisor.Apply(ctx, serverID, 1, byServer[serverID]); err != nil {
			stopCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			defer cancel()
			_ = supervisor.Stop(stopCtx)
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			if runtime.MemoryStopping(ctx) {
				return supervisor.Stop(context.Background())
			}
			stopCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			defer cancel()
			return supervisor.Stop(stopCtx)
		case profile := <-profileEvents:
			if err := startProfile(profile, true); err != nil {
				talk.With("projection:"+profile.ServerID).Errorf("start activated profile: %v", err)
			}
		case event := <-repositoryDeletions:
			err := lifecycle.ObserveRemoteDeletion(event.key.ServerID, event.key.RepoID)
			if err == nil {
				// The durable fence wins before cancellation. If stopping fails,
				// no later projection can restart this runtime; the state lane
				// retries stopping from the local receipt without another query.
				delete(runtimes, event.key)
				stopCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
				err = supervisor.DetachLocal(stopCtx, event.key)
				if err == nil && stopProvisioning != nil {
					err = stopProvisioning(stopCtx, event.key.ServerID, event.key.RepoID)
				}
				cancel()
				if err == nil {
					err = cleanupRemoteDeletedCopies(ctx, lifecycle, event.key)
				}
				view := currentViews[event.key.ServerID]
				syncProjectionKnowledge(ipc, event.key.ServerID, view, runtimes, lifecycle)
				if err == nil {
					talk.With("state:"+event.key.ServerID).Infof("repository %s withdrawn by server; local files preserved, metadata removed", event.key.RepoID)
				}
			}
			event.done <- err
		case serverID := <-removedEvents:
			// Removed on this computer; the detachment is already durable.
			// Stop every lane now instead of waiting for a refusal that an
			// unreachable server never sends.
			reservationRefreshes.pauseRemoved(serverID)
			stopMonitor(serverID)
			freshness.Detached(serverID, true)
			if scoped, ok := shareCache.(interface{ SetDetached(string, bool) }); ok {
				scoped.SetDetached(serverID, true)
			}
			stopCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			if err := supervisor.SuspendServer(stopCtx, serverID); err != nil {
				talk.With("projection:"+serverID).Warnf("suspend removed server: %v", err)
			}
			cancel()
			talk.With("projection:" + serverID).Infof("server removed on this computer; polling stopped until it is activated again")
		case serverID := <-detachedEvents:
			// Activation and suspension are serialized in this loop. If a new
			// profile won the race, a late event from the old proof must not stop
			// the replacement pipelines.
			if !reservationRefreshes.Paused(serverID) {
				continue
			}
			stopCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			if err := supervisor.SuspendServer(stopCtx, serverID); err != nil {
				talk.With("projection:"+serverID).Warnf("suspend detached repositories: %v", err)
			}
			cancel()
		case profile := <-timeoutEvents:
			if reservationRefreshes.Paused(profile.ServerID) {
				continue
			}
			reservationRefreshes.UpdateProfile(profile)
			stampSessionTimeout(runtimes, profile.ServerID, profile.SVNTimeout())
			if view, ok := currentViews[profile.ServerID]; ok {
				if err := reconcileProjectedView(ctx, supervisor, ipc, profile.ServerID, view, runtimes, lifecycle); err != nil && ctx.Err() == nil {
					talk.With("projection:"+profile.ServerID).Errorf("apply session timeout: %v", err)
				}
				reservationRefreshes.Schedule(profile.ServerID)
			}
		case update := <-updates:
			if reservationRefreshes.Paused(update.serverID) {
				continue
			}
			currentViews[update.serverID] = update.view
			freshness.Synced(update.serverID, update.view)
			ready, pendingRequired := repositoryReadiness(update.serverID, update.view, runtimes)
			realmAlias := update.view.RealmAlias
			if projectRealmAlias != nil {
				realmAlias = projectRealmAlias(update.serverID, update.view.RealmID, realmAlias)
			}
			ipc.RegisterActivation(freshness.Apply(contract.ActivationStatus{ServerID: update.serverID, DisplayName: update.displayName, ClientRole: update.view.ClientRole, RealmID: update.view.RealmID, RealmAlias: realmAlias, Address: update.address, ClientID: update.clientID, SSHPort: update.sshPort, CanCreateRepositories: update.view.CanCreateRepositories(), RepositoriesReady: ready, PendingRequiredRepos: pendingRequired, SessionTimeoutMin: sessionTimeoutMinutes(update.serverID, runtimes), DemoExpiresAt: update.demoExpiresAt}))
			if err := reconcileProjectedView(ctx, supervisor, ipc, update.serverID, update.view, runtimes, lifecycle); err != nil {
				if ctx.Err() == nil {
					talk.With("projection:"+update.serverID).Errorf("reconcile generation %d: %v", update.view.Generation, err)
				}
				continue
			}
			reservationRefreshes.UpdateView(update.serverID, update.view)
			shareRefreshes.Schedule(update.serverID, update.view)
		case synced := <-syncs:
			if reservationRefreshes.Paused(synced.serverID) {
				continue
			}
			// A newer generation is reconciled by the updates lane. For the
			// generation already held here, recompute only daemon-owned overlays
			// without inventing a new server generation.
			if view, ok := currentViews[synced.serverID]; ok && view.Generation == synced.view.Generation && supervisor.NeedsStartRetry(synced.serverID, view.Generation) {
				err := supervisor.ApplyLocalAttachment(ctx, synced.serverID, view.Generation, attachedProjection(synced.serverID, view, runtimes), func(item reposupervisor.Desired) {
					if r, ok := runtimes[item.Key]; ok {
						r.state.SetProjection(item.URL, item.Access)
					}
				})
				if err != nil {
					if ctx.Err() == nil {
						talk.With("projection:"+synced.serverID).Warnf("retry pending repository start: %v", err)
					}
				} else {
					reservationRefreshes.UpdateView(synced.serverID, view)
				}
			}
			syncProjectionOnSuccessfulPoll(ipc, synced, currentViews, runtimes, lifecycle, shareRefreshes)
		case serverID := <-publicShareEvents:
			if reservationRefreshes.Paused(serverID) {
				continue
			}
			if view, ok := currentViews[serverID]; ok {
				shareRefreshes.Schedule(serverID, view)
			}
		case attachment := <-attachmentEvents:
			repo := attachment.Repo
			key := reposupervisor.Key{ServerID: repo.ServerID, RepoID: repo.ID}
			if lifecycle.RemoteDeleted(key.ServerID, key.RepoID) && !attachment.Quiesce {
				// A late provisioning completion cannot defeat a newer receipt.
				if attachment.Result != nil {
					attachment.Result <- errors.New("repository withdrawn during recovery")
				}
				continue
			}
			if repo.Purpose == clientview.PurposeUploadShelf && !attachment.Quiesce {
				if attachment.Result != nil {
					attachment.Result <- errors.New("canonical recovery is unavailable for upload shelves")
				}
				if view, ok := currentViews[repo.ServerID]; ok {
					syncProjectionKnowledge(ipc, repo.ServerID, view, runtimes, lifecycle)
				}
				continue
			}
			if attachment.Quiesce {
				old, exists := runtimes[key]
				view, hasView := currentViews[repo.ServerID]
				if attachment.Detach {
					if exists {
						delete(runtimes, key)
					}
					err := supervisor.DetachLocal(ctx, key)
					if err != nil {
						if exists {
							runtimes[key] = old
						}
					} else if hasView {
						syncProjectionKnowledge(ipc, repo.ServerID, view, runtimes, lifecycle)
						reservationRefreshes.UpdateView(repo.ServerID, view)
					} else {
						ipc.MarkRepoDetached(repo.ServerID, repo.ID)
					}
					attachment.Result <- err
					continue
				}
				if !hasView {
					attachment.Result <- fmt.Errorf("attached runtime or authoritative projection is unavailable")
					continue
				}
				attachment.Result <- quiesceProjectedRuntime(ctx, supervisor, attachment, view, runtimes, lifecycle)
				continue
			}
			if reservationRefreshes.Paused(repo.ServerID) {
				if attachment.Result != nil {
					attachment.Result <- errors.New("server access suspended during recovery")
				}
				continue
			}
			if _, exists := runtimes[key]; exists {
				if attachment.Result != nil {
					attachment.Result <- errors.New("repository runtime already exists")
				}
				continue
			}
			state := ipc.RegisterRepoAccess(repo.ID, repo.RepoURL, repo.LocalPath, repo.ServerID, repo.Access)
			runtimes[key] = repoRuntime{config: repo, state: state}
			view, exists := currentViews[repo.ServerID]
			if !exists {
				if attachment.Result != nil {
					attachment.Result <- errors.New("authoritative projection unavailable")
				}
				continue
			}
			applyRealmOwnership(repo.ServerID, view, runtimes)
			desired := attachedProjection(repo.ServerID, view, runtimes)
			startErr := supervisor.ApplyAddedAttachment(ctx, key, view.Generation, desired, func(item reposupervisor.Desired) {
				if runtime, ok := runtimes[item.Key]; ok {
					runtime.state.SetProjection(item.URL, item.Access)
				}
			})
			if startErr != nil && ctx.Err() == nil {
				talk.With("projection:"+repo.ServerID).Errorf("attach repository %s: %v", repo.ID, startErr)
			}
			syncProjectionKnowledge(ipc, repo.ServerID, view, runtimes, lifecycle)
			reservationRefreshes.UpdateView(repo.ServerID, view)
			if attachment.Result != nil {
				attachment.Result <- startErr
			}
		}
	}
}

func syncProjectionOnSuccessfulPoll(ipc *ipcserver.Server, synced projectionUpdate, currentViews map[string]clientview.View, runtimes map[reposupervisor.Key]repoRuntime, lifecycle *localrepo.Store, shares *publicShareRefreshCoordinator) bool {
	current, ok := currentViews[synced.serverID]
	if !ok || current.Generation != synced.view.Generation {
		return false
	}
	syncProjectionKnowledge(ipc, synced.serverID, synced.view, runtimes, lifecycle)
	// A successful unchanged poll is still a refresh opportunity. Public
	// shares can change without a new repository projection generation, and
	// their freshness must come from a real list, not merely a newer timestamp.
	shares.Poll(synced.serverID, synced.view)
	return true
}

func stampSessionTimeout(runtimes map[reposupervisor.Key]repoRuntime, serverID string, timeout time.Duration) {
	for key, runtime := range runtimes {
		if key.ServerID != serverID {
			continue
		}
		runtime.config.SessionTimeout = timeout
		runtimes[key] = runtime
	}
}

func sessionTimeoutMinutes(serverID string, runtimes map[reposupervisor.Key]repoRuntime) int {
	for key, runtime := range runtimes {
		if key.ServerID != serverID {
			continue
		}
		timeout := runtime.config.SessionTimeout
		if timeout <= 0 {
			timeout = clientprofile.DefaultSessionTimeout
		}
		return int(timeout / time.Minute)
	}
	return int(clientprofile.DefaultSessionTimeout / time.Minute)
}

// errDemoEnded is an identity refusal this client can state without asking:
// the demo server announced the end, and after it every credential is refused.
// isDetachedClient recognises it through the same sentence the server uses.
var errDemoEnded = errors.New("demo ended: proof does not match one live staged or active client")

// demoDeadlinePassed reports whether the demo announcement beside the view
// names a moment that has passed. No announcement, or an unreadable one, is
// never a reason to stop: every ordinary server answers false here.
func demoDeadlinePassed(sync clientview.SyncConfig, now time.Time) bool {
	deadline, err := time.Parse(time.RFC3339, demoExpiresAt(sync))
	return err == nil && !now.Before(deadline)
}

// demoExpiresAt reads the demo server's announcement from the service
// projection: clients/<id>/demo.json, checked out next to view.json. Empty for
// every server without a demo policy, and for an unreadable file - the
// countdown is presentation, never a reason to stop synchronising.
//
// Read from the working copy rather than carried in the view on purpose: once
// the realm is removed the projection can no longer be updated, and the file
// already on disk is what lets the interface say the demo ended instead of
// showing an unreachable server.
func demoExpiresAt(sync clientview.SyncConfig) string {
	if strings.TrimSpace(sync.WorkingCopy) == "" {
		return ""
	}
	dir := filepath.Dir(filepath.Clean(strings.TrimSpace(sync.RelativeViewPath)))
	demo, found, err := clientview.LoadDemo(filepath.Join(sync.WorkingCopy, dir, clientview.DemoFileName))
	if err != nil || !found {
		return ""
	}
	return demo.ExpiresAt.Format(time.RFC3339)
}
