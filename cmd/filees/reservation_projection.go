package main

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"filees/internal/gui/projectionrefresh"
	"filees/pkg/client"
	"filees/pkg/clientprofile"
	"filees/pkg/clientview"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"filees/pkg/passport"
	"filees/pkg/reposupervisor"
	reservationv1 "filees/pkg/reservation/v1"
	"filees/pkg/reservationclient"
	"filees/pkg/runtime"
	"filees/pkg/talk"
)

// reservationProjectionCoordinator owns the desktop daemon's independent
// state lane. Transactional SVN operations never run through this object:
// every refresh opens the reservation-v1 SSH command on its own connection,
// while projectionrefresh guarantees at most one such request sequence per
// server and allows different servers to progress independently.
type reservationProjectionCoordinator struct {
	ctx       context.Context
	ipc       *ipcserver.Server
	scheduler *projectionrefresh.Scheduler
	heads     *headLane
	newClient func(clientprofile.Profile) (reservationFetcher, error)
	// onServerViewProduced carries what the server said about publishing this
	// client's view. It rides the reservation fetch rather than a request of
	// its own: the query attaches to work already happening, which is what
	// keeps the session count where the server hardening expects it.
	onServerViewProduced func(serverID string, generation int64, producedAt time.Time)
	onServerDisplayName  func(serverID, displayName string)
	// Reuse this lane's existing cadence for independent read-only presenters.
	// They must not wait for the service working copy's SVN poll to complete.
	onStatePoll func(string, clientview.View)
	// onDetached carries the one fact no local measurement can produce: the
	// server was reached and refused this client. It rides the same fetch,
	// like onServerViewProduced, rather than asking a question of its own.
	onDetached          func(serverID string, detached bool)
	lifecycle           *localrepo.Store
	onRepositoryDeleted func(context.Context, reposupervisor.Key) error
	terminalApplied     map[reposupervisor.Key]bool

	mu               sync.RWMutex
	profiles         map[string]clientprofile.Profile
	profileEpochs    map[string]uint64
	mutationEpochs   map[reposupervisor.Key]uint64
	mutating         map[reposupervisor.Key]int
	views            map[string]clientview.View
	viewEpochs       map[string]uint64
	batchLegacyUntil map[string]time.Time
	pagedLegacyUntil map[string]time.Time
	results          map[reposupervisor.Key]cachedReservationResult
	// detached remembers which servers have told us this client is no longer
	// one of theirs, so the fact is stated once instead of every cycle.
	detached map[string]bool
	// paused is the transport consequence of detached. A revoked credential is
	// terminal, not an offline server: periodic ticks remain local and must not
	// open another SSH session until activation supplies a new profile.
	paused   map[string]bool
	overlays map[reposupervisor.Key]reservationLocalOverlay
	started  map[string]bool
}

type reservationFetcher interface {
	Fetch(context.Context, string) (reservationv1.Result, error)
}

type cachedReservationResult struct {
	invalidated  bool
	storageErr   error
	profileEpoch uint64
	receivedAt   time.Time
	result       reservationv1.Result
	// offline means the server could not be reached. detached means it was
	// reached and refused us: this client is no longer one of its own. They
	// call for opposite responses - wait, versus activate again - so they are
	// two fields and never one.
	offline      bool
	offlineCause error // preserve the real worker/transport refusal, not only "offline"
	detached     bool
	present      bool
}

type reservationLocalOverlay struct {
	svn       client.Client
	wc        string
	passports *passport.Manager
}

func newReservationProjectionCoordinator(ctx context.Context, ipc *ipcserver.Server) *reservationProjectionCoordinator {
	coordinator := &reservationProjectionCoordinator{
		ctx: ctx, ipc: ipc,
		profiles:         make(map[string]clientprofile.Profile),
		profileEpochs:    make(map[string]uint64),
		views:            make(map[string]clientview.View),
		viewEpochs:       make(map[string]uint64),
		batchLegacyUntil: make(map[string]time.Time),
		pagedLegacyUntil: make(map[string]time.Time),
		results:          make(map[reposupervisor.Key]cachedReservationResult),
		detached:         make(map[string]bool),
		paused:           make(map[string]bool),
		overlays:         make(map[reposupervisor.Key]reservationLocalOverlay),
		started:          make(map[string]bool),
		terminalApplied:  make(map[reposupervisor.Key]bool),
	}
	coordinator.newClient = func(profile clientprofile.Profile) (reservationFetcher, error) {
		timeout := profile.SVNTimeout()
		if timeout <= 0 || timeout > 90*time.Second {
			timeout = 90 * time.Second
		}
		return reservationclient.New(reservationclient.Config{
			Address: profile.Address, Port: profile.SSHPort,
			IdentityFile: profile.IdentityFile, KnownHosts: profile.KnownHosts,
			Timeout: timeout,
		})
	}
	coordinator.scheduler = projectionrefresh.New(ctx, coordinator.refresh)
	coordinator.heads = newHeadLane(ctx, coordinator)
	return coordinator
}

func (coordinator *reservationProjectionCoordinator) Close() {
	if coordinator != nil && coordinator.heads != nil {
		coordinator.mu.Lock()
		coordinator.heads.closed = true
		for id, clock := range coordinator.heads.clocks {
			clock.stop()
			delete(coordinator.heads.clocks, id)
		}
		coordinator.mu.Unlock()
		coordinator.heads.schedule.Close()
	}
	if coordinator != nil && coordinator.scheduler != nil {
		coordinator.scheduler.Close()
	}
}

// UpdateProfile installs transport parameters and starts one periodic trigger
// loop. The current view (if any) schedules the immediate refresh; keeping that
// ordering prevents a fast proof refusal from racing activation's restoration
// of the local pipelines.
func (coordinator *reservationProjectionCoordinator) UpdateProfile(profile clientprofile.Profile) {
	if coordinator == nil || profile.ServerID == "" {
		return
	}
	coordinator.mu.Lock()
	old, exists := coordinator.profiles[profile.ServerID]
	if exists && (old.ClientID != profile.ClientID || old.Address != profile.Address || old.SSHPort != profile.SSHPort || old.IdentityFile != profile.IdentityFile || old.KnownHosts != profile.KnownHosts) {
		coordinator.profileEpochs[profile.ServerID]++
		coordinator.invalidateHeadsLocked(profile.ServerID)
		delete(coordinator.batchLegacyUntil, profile.ServerID)
		delete(coordinator.pagedLegacyUntil, profile.ServerID)
		for key := range coordinator.results {
			if key.ServerID == profile.ServerID {
				delete(coordinator.results, key)
			}
		}
	}
	coordinator.profiles[profile.ServerID] = profile
	start := !coordinator.started[profile.ServerID]
	if start {
		coordinator.started[profile.ServerID] = true
	}
	coordinator.mu.Unlock()
	if start {
		runtime.Go(coordinator.ctx, func() { coordinator.periodic(profile.ServerID) })
	}
}

// Profile returns the transport parameters known for serverID.
//
// The names live here because this is where they were last seen. A caller
// reacting to a detachment cannot go to the profile store for them: for a
// self-detachment the credentials have already been removed, and for a revoked
// client the server has stopped answering the question.
func (coordinator *reservationProjectionCoordinator) Profile(serverID string) (clientprofile.Profile, bool) {
	if coordinator == nil {
		return clientprofile.Profile{}, false
	}
	coordinator.mu.RLock()
	defer coordinator.mu.RUnlock()
	profile, ok := coordinator.profiles[serverID]
	return profile, ok
}

func (coordinator *reservationProjectionCoordinator) periodic(serverID string) {
	for {
		coordinator.mu.RLock()
		interval := coordinator.profiles[serverID].PollInterval
		coordinator.mu.RUnlock()
		if interval <= 0 {
			interval = 30 * time.Second
		}
		timer := time.NewTimer(interval)
		select {
		case <-coordinator.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			coordinator.Poll(serverID)
		}
	}
}

// Resume permits transport again after an explicit activation event. It does
// not clear the projected detached state: only the first successful exchange
// is evidence that the replacement credential is live.
func (coordinator *reservationProjectionCoordinator) Resume(serverID string) bool {
	if coordinator == nil || serverID == "" {
		return false
	}
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if !coordinator.paused[serverID] {
		return false
	}
	delete(coordinator.paused, serverID)
	coordinator.invalidateHeadsLocked(serverID)
	return true
}

func (coordinator *reservationProjectionCoordinator) Paused(serverID string) bool {
	if coordinator == nil || serverID == "" {
		return false
	}
	coordinator.mu.RLock()
	defer coordinator.mu.RUnlock()
	return coordinator.paused[serverID]
}

// UpdateView publishes the current set of server-owned repositories into the
// state lane and wires their RepoState presenters, including remote folders
// without a local working copy.
func (coordinator *reservationProjectionCoordinator) UpdateView(serverID string, view clientview.View) {
	if coordinator == nil || serverID == "" {
		return
	}
	coordinator.mu.Lock()
	previous, known := coordinator.views[serverID]
	changed := !known || coordinator.viewEpochs[serverID] != coordinator.profileEpochs[serverID] || !sameReservationView(previous, view)
	coordinator.views[serverID] = view
	coordinator.viewEpochs[serverID] = coordinator.profileEpochs[serverID]
	if changed {
		coordinator.invalidateHeadsLocked(serverID)
		for key := range coordinator.results {
			if key.ServerID == serverID {
				coordinator.invalidateLocked(key)
			}
		}
	}
	projected := make(map[string]struct{}, len(view.Repositories))
	for _, repo := range view.Repositories {
		projected[repo.RepoID] = struct{}{}
	}
	for key := range coordinator.results {
		if key.ServerID != serverID {
			continue
		}
		if _, exists := projected[key.RepoID]; !exists {
			delete(coordinator.results, key)
		}
	}
	coordinator.mu.Unlock()
	coordinator.wireView(serverID, view)
	if changed {
		coordinator.Schedule(serverID)
		if coordinator.heads != nil {
			coordinator.heads.schedule.Schedule(serverID)
		}
	}
}

// A heartbeat timestamp is not a changed scope. Keep all identity, generation,
// policy and repository fields in the comparison; a new view must still fence
// ownership and request a follow-up even if a previous read is in flight.
func sameReservationView(a, b clientview.View) bool {
	a.GeneratedAt, b.GeneratedAt = time.Time{}, time.Time{}
	return reflect.DeepEqual(a, b)
}

func (coordinator *reservationProjectionCoordinator) wireView(serverID string, view clientview.View) {
	if coordinator.ipc == nil {
		return
	}
	for _, projected := range view.Repositories {
		state := coordinator.ipc.RepoState(serverID, projected.RepoID)
		if state == nil {
			continue
		}
		key := reposupervisor.Key{ServerID: serverID, RepoID: projected.RepoID}
		state.SetReservationListFunc(func(ctx context.Context) (ipcserver.ReservationSnapshot, error) {
			return coordinator.snapshot(ctx, key)
		})
	}
}

func (coordinator *reservationProjectionCoordinator) AttachLocal(key reposupervisor.Key, svn client.Client, wc string, manager *passport.Manager) {
	if coordinator == nil || svn == nil || wc == "" {
		return
	}
	coordinator.mu.Lock()
	coordinator.overlays[key] = reservationLocalOverlay{svn: svn, wc: wc, passports: manager}
	coordinator.mu.Unlock()
}

func (coordinator *reservationProjectionCoordinator) DetachLocal(key reposupervisor.Key) {
	if coordinator == nil {
		return
	}
	coordinator.mu.Lock()
	delete(coordinator.overlays, key)
	coordinator.mu.Unlock()
}

func (coordinator *reservationProjectionCoordinator) Schedule(serverID string) {
	coordinator.requestRefresh(serverID, true)
}

// Poll is an observation hint from a timer or missing cache, not evidence of a
// server-side mutation. It joins the current pass without queuing another one.
func (coordinator *reservationProjectionCoordinator) Poll(serverID string) {
	coordinator.requestRefresh(serverID, false)
}

func (coordinator *reservationProjectionCoordinator) requestRefresh(serverID string, invalidate bool) {
	if coordinator == nil {
		return
	}
	coordinator.mu.Lock()
	paused := coordinator.paused[serverID]
	if invalidate {
		for key := range coordinator.results {
			if key.ServerID == serverID {
				coordinator.invalidateLocked(key)
			}
		}
	}
	coordinator.mu.Unlock()
	if !paused {
		if invalidate {
			coordinator.scheduler.Schedule(serverID)
		} else {
			coordinator.scheduler.Poll(serverID)
		}
	}
}

func (coordinator *reservationProjectionCoordinator) refresh(ctx context.Context, serverID string) {
	release, admissionErr := runtime.EnterOperation(ctx)
	if admissionErr != nil {
		return
	}
	defer release()
	coordinator.mu.RLock()
	profile, hasProfile := coordinator.profiles[serverID]
	profileEpoch := coordinator.profileEpochs[serverID]
	mutationEpochs := make(map[reposupervisor.Key]uint64)
	for key, epoch := range coordinator.mutationEpochs {
		mutationEpochs[key] = epoch
	}
	view, hasView := coordinator.views[serverID]
	paused := coordinator.paused[serverID]
	coordinator.mu.RUnlock()
	if !hasProfile || !hasView || paused {
		return
	}
	if coordinator.onStatePoll != nil {
		coordinator.onStatePoll(serverID, view)
	}
	fetcher, err := coordinator.newClient(profile)
	if err != nil {
		coordinator.markServerOffline(serverID, view, err)
		return
	}
	if broker, ok := fetcher.(interface {
		FetchServerState(context.Context) (reservationv1.Result, error)
	}); ok {
		requestStarted := time.Now()
		result, stateErr := broker.FetchServerState(ctx)
		if isDetachedClient(stateErr) {
			coordinator.pauseDetached(serverID, view, stateErr)
			return
		}
		if stateErr == nil {
			coordinator.mu.RLock()
			if coordinator.profileEpochs[serverID] != profileEpoch {
				coordinator.mu.RUnlock()
				return
			}
			stateErr = reservationclient.StoreServerState(reservationclient.ServerStatePath(profile.CachePath), serverID, result, time.Since(requestStarted))
			coordinator.mu.RUnlock()
			if stateErr == nil && coordinator.onServerDisplayName != nil {
				coordinator.onServerDisplayName(serverID, result.ServerDisplayName)
			}
		}
		if stateErr != nil {
			// Older brokers reject this selector. Keep the last known label
			// and continue the unchanged v1 reservation lane.
			talk.With("state:"+serverID).Warnf("server metadata remains unverified: %v", stateErr)
		}
	}
	repoIDs := make([]string, 0, len(view.Repositories))
	for _, repo := range view.Repositories {
		if repo.State == "active" && !coordinator.lifecycle.RemoteDeleted(serverID, repo.RepoID) {
			repoIDs = append(repoIDs, repo.RepoID)
		}
	}
	// A disappeared repo must still be queried. Its durable local attachment
	// is only a selector; only the authenticated emitter can settle its fate.
	if coordinator.lifecycle != nil && coordinator.onRepositoryDeleted != nil {
		active := make(map[string]bool)
		for _, id := range repoIDs {
			active[id] = true
		}
		for _, record := range coordinator.lifecycle.List() {
			if record.ServerID != serverID || record.RepoID == "" || active[record.RepoID] {
				continue
			}
			key := reposupervisor.Key{ServerID: serverID, RepoID: record.RepoID}
			coordinator.mu.RLock()
			applied := coordinator.terminalApplied[key]
			coordinator.mu.RUnlock()
			if applied {
				continue
			}
			if record.RemoteDeletionObserved {
				if err := coordinator.onRepositoryDeleted(ctx, key); err == nil {
					coordinator.markTerminalApplied(key)
				}
				continue
			}
			switch record.State {
			case localrepo.StateAttached, localrepo.StateAttaching, localrepo.StateRelocating, localrepo.StateReconciling, localrepo.StateRepositoryCreated, localrepo.StateError:
			default:
				continue
			}
			stateFetcher, ok := fetcher.(interface {
				FetchState(context.Context, string) (reservationv1.Result, error)
			})
			if !ok {
				continue
			}
			result, err := stateFetcher.FetchState(ctx, record.RepoID)
			if err != nil {
				if isDetachedClient(err) {
					coordinator.pauseDetached(serverID, view, err)
					return
				}
				talk.With("state:"+serverID).Warnf("repository %s lifecycle is unverified: %v", record.RepoID, err)
				continue
			}
			if result.Schema != reservationv1.StateSchema || result.RepoID != record.RepoID || result.RepositoryState != "deleted" || result.Stale || result.Unknown {
				continue
			}
			if err := coordinator.onRepositoryDeleted(ctx, key); err != nil {
				talk.With("state:"+serverID).Warnf("apply repository %s deletion: %v", record.RepoID, err)
			} else {
				coordinator.markTerminalApplied(key)
			}
		}
	}
	sort.Strings(repoIDs)
	skipped := len(view.Repositories) - len(repoIDs)
	fetched, failed := 0, 0
	var firstErr error
	var firstErrRepo string
	batch := coordinator.batchReader(fetcher, profile, view)
	for _, repoID := range repoIDs {
		requestStarted := time.Now()
		var result reservationv1.Result
		var fetchErr error
		if batch != nil {
			result, requestStarted, fetchErr = batch.fetch(ctx, repoID)
			if errors.Is(fetchErr, reservationclient.ErrBatchUnsupported) {
				coordinator.mu.Lock()
				if coordinator.profileEpochs[serverID] == profileEpoch {
					coordinator.batchLegacyUntil[serverID] = time.Now().Add(5 * time.Minute)
				}
				coordinator.mu.Unlock()
				batch = nil
				requestStarted = time.Now()
			}
		}
		if batch == nil {
			result, fetchErr = fetchReservationProjection(ctx, fetcher, repoID)
		}
		if isDetachedClient(fetchErr) {
			failed++
			firstErr, firstErrRepo = fetchErr, repoID
			break
		}
		key := reposupervisor.Key{ServerID: serverID, RepoID: repoID}
		coordinator.mu.Lock()
		if coordinator.profileEpochs[serverID] != profileEpoch || !sameReservationView(coordinator.views[serverID], view) {
			coordinator.mu.Unlock()
			return // response belongs to the previous activation/transport
		}
		if coordinator.mutating[key] > 0 || coordinator.mutationEpochs[key] != mutationEpochs[key] {
			coordinator.mu.Unlock()
			continue // write overlaps this read; only the queued next pass may confirm it
		}
		if fetchErr != nil {
			cached := coordinator.results[key]
			cached.offline = true
			cached.offlineCause = fetchErr
			coordinator.results[key] = cached
		} else {
			// Keep the terminal presentation coherent throughout a validation
			// pass. One successful repo is not enough to reattach a server whose
			// remaining repos may still reject the same replacement proof.
			storageErr := coordinator.results[key].storageErr
			storage := result.StorageWrite
			elapsed := time.Since(requestStarted)
			if storage != nil && (storage.State == "blocked" || (storage.State == "available" && storage.MeasuredAt != nil && !storage.MeasuredAt.IsZero() && storage.ValidForSeconds > 0 && storage.ValidForSeconds <= 180 && elapsed >= 0 && elapsed < time.Duration(storage.ValidForSeconds)*time.Second)) {
				// A failed persistence must keep writes blocked in memory too.
				storageErr = reservationclient.ObserveStorage(profile.CachePath, serverID, repoID, result, elapsed)
			}
			observedAt := requestStarted // includes server work and transit, also on legacy
			coordinator.results[key] = cachedReservationResult{storageErr: storageErr, result: result, profileEpoch: profileEpoch, receivedAt: observedAt, present: true, detached: coordinator.detached[serverID]}
		}
		coordinator.mu.Unlock()
		// Every repository on one server shares that server's client view, so
		// the first answer settles it for the whole refresh.
		if fetchErr == nil && coordinator.onServerViewProduced != nil && result.ViewGeneratedAt != nil {
			coordinator.onServerViewProduced(serverID, result.ViewGeneration, *result.ViewGeneratedAt)
		}
		if fetchErr != nil {
			failed++
			if firstErr == nil {
				firstErr, firstErrRepo = fetchErr, repoID
			}
		} else {
			fetched++
		}
		if ctx.Err() != nil {
			return
		}
	}
	// One line per cycle, not one per repository. Two problems motivated
	// this. A successful cycle used to leave no trace at all, so "the lane
	// works" and "the lane is wedged" looked identical from the log and had
	// to be told apart by reading code. And a server without the worker
	// emitted one warning per repository per cycle, which buried everything
	// else: twelve repositories produced a warning every few seconds.
	lg := talk.With("reservation-projection:" + serverID)
	switch {
	case failed == 0 && fetched > 0:
		// A success already in flight cannot undo a refusal observed by the
		// other lane. Only explicit activation resumes a paused profile.
		if coordinator.Paused(serverID) {
			return
		}
		if coordinator.onDetached != nil {
			coordinator.onDetached(serverID, false)
		}
		coordinator.forgetDetached(serverID)
		lg.Infof("state refreshed: %d ok, %d not active", fetched, skipped)
	case failed > 0 && isDetachedClient(firstErr):
		coordinator.pauseDetached(serverID, view, firstErr)
		return
	case failed > 0:
		lg.Warnf("state refresh: %d ok, %d failed, %d not active; first failure repo %s: %v",
			fetched, failed, skipped, firstErrRepo, firstErr)
	}
	if coordinator.ipc != nil {
		coordinator.ipc.Emit(contract.NewEvent("", 0, contract.EvProjectionChanged, "", nil))
	}
}

func fetchReservationProjection(ctx context.Context, fetcher reservationFetcher, repoID string) (reservationv1.Result, error) {
	if broker, ok := fetcher.(interface {
		FetchAutolockStorage(context.Context, string) (reservationv1.Result, error)
	}); ok {
		return broker.FetchAutolockStorage(ctx, repoID)
	}
	if broker, ok := fetcher.(interface {
		FetchAutolock(context.Context, string) (reservationv1.Result, error)
	}); ok {
		return broker.FetchAutolock(ctx, repoID)
	}
	return fetcher.Fetch(ctx, repoID) // legacy injected transports never confer ownership
}

func (coordinator *reservationProjectionCoordinator) markTerminalApplied(key reposupervisor.Key) {
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	coordinator.terminalApplied[key] = true
}

// detectDetached is the view lane's entrance to the same terminal state. Both
// SSH commands authenticate with the same profile, so either authoritative
// refusal is enough to stop both periodic transports.
func (coordinator *reservationProjectionCoordinator) detectDetached(serverID string, cause error) {
	if coordinator == nil || serverID == "" || !isDetachedClient(cause) {
		return
	}
	coordinator.mu.RLock()
	view := coordinator.views[serverID]
	coordinator.mu.RUnlock()
	coordinator.pauseDetached(serverID, view, cause)
}

// pauseDetached turns one authoritative refusal into a stable local state.
// Every repository uses the same client credential, therefore the first
// refusal settles the whole server and further per-repository calls would only
// repeat a request which cannot succeed.
func (coordinator *reservationProjectionCoordinator) pauseDetached(serverID string, view clientview.View, cause error) {
	coordinator.mu.Lock()
	first := !coordinator.detached[serverID]
	coordinator.detached[serverID] = true
	coordinator.paused[serverID] = true
	coordinator.invalidateHeadsLocked(serverID)
	for _, repo := range view.Repositories {
		key := reposupervisor.Key{ServerID: serverID, RepoID: repo.RepoID}
		cached := coordinator.results[key]
		cached.detached = true
		cached.offline = false
		coordinator.results[key] = cached
	}
	coordinator.mu.Unlock()
	if first && coordinator.onDetached != nil {
		coordinator.onDetached(serverID, true)
	}
	if first {
		talk.With("reservation-projection:"+serverID).Warnf("ten klient został odłączony od serwera i nie ma tu już uprawnień; "+
			"odpytywanie zatrzymano do czasu ponownej aktywacji (%v)", cause)
	}
	if coordinator.ipc != nil {
		coordinator.ipc.Emit(contract.NewEvent("", 0, contract.EvProjectionChanged, "", nil))
	}
}

// pauseRemoved stops this server's state lane after the owner removed the
// server on this computer (server.detach or server.force_drop). Unlike
// pauseDetached it reports nothing to onDetached: the remover already wrote
// the durable detachment with its own cause ("self" or "forced"), and the
// refusal path would overwrite it with "revoked". Waiting for that refusal is
// no option either: a removed server that never answers would be polled
// until the daemon restarted.
func (coordinator *reservationProjectionCoordinator) pauseRemoved(serverID string) {
	if coordinator == nil || serverID == "" {
		return
	}
	coordinator.mu.Lock()
	coordinator.detached[serverID] = true
	coordinator.paused[serverID] = true
	coordinator.invalidateHeadsLocked(serverID)
	coordinator.mu.Unlock()
	if coordinator.ipc != nil {
		coordinator.ipc.Emit(contract.NewEvent("", 0, contract.EvProjectionChanged, "", nil))
	}
}

// isDetachedClient reports whether the server refused us because this client
// is no longer one of its own.
//
// The sentence comes from pkg/activation and is precise; what was missing is
// that it is terminal. It entered the same branch as a dropped connection,
// which carries a retry policy, so the daemon knocked once a minute forever
// while the interface called the server unavailable.
func isDetachedClient(err error) bool {
	if err == nil {
		return false
	}
	return client.IsIdentityRefused(err) || strings.Contains(strings.ToLower(err.Error()), "proof does not match one live staged or active client")
}

// markDetached records the state and reports whether this is the first time,
// which is the only time it should be said.
func (coordinator *reservationProjectionCoordinator) markDetached(serverID string) bool {
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if coordinator.detached == nil {
		coordinator.detached = map[string]bool{}
	}
	if coordinator.detached[serverID] {
		return false
	}
	coordinator.detached[serverID] = true
	return true
}

// forgetDetached clears the state so a re-activated client is announced again
// if it is ever detached a second time.
func (coordinator *reservationProjectionCoordinator) forgetDetached(serverID string) {
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	delete(coordinator.detached, serverID)
	for key, cached := range coordinator.results {
		if key.ServerID == serverID {
			cached.detached = false
			coordinator.results[key] = cached
		}
	}
}

func (coordinator *reservationProjectionCoordinator) markServerOffline(serverID string, view clientview.View, cause error) {
	coordinator.mu.Lock()
	for _, repo := range view.Repositories {
		key := reposupervisor.Key{ServerID: serverID, RepoID: repo.RepoID}
		cached := coordinator.results[key]
		cached.offline = true
		cached.offlineCause = cause
		coordinator.results[key] = cached
	}
	coordinator.mu.Unlock()
	talk.With("reservation-projection:"+serverID).Warnf("state lane unavailable: %v", cause)
	if coordinator.ipc != nil {
		coordinator.ipc.Emit(contract.NewEvent("", 0, contract.EvProjectionChanged, "", nil))
	}
}

func (coordinator *reservationProjectionCoordinator) snapshot(ctx context.Context, key reposupervisor.Key) (ipcserver.ReservationSnapshot, error) {
	coordinator.mu.RLock()
	cached := coordinator.results[key]
	overlay, attached := coordinator.overlays[key]
	view, hasView := coordinator.views[key.ServerID]
	coordinator.mu.RUnlock()
	// The refresh asks only about repositories the view calls active. One the
	// view lists in another state (its first publication still running) was
	// never asked and cannot hold our reservations: say so, not "unknown".
	if !cached.present && hasView {
		for _, repo := range view.Repositories {
			if repo.RepoID == key.RepoID && repo.State != "active" {
				return ipcserver.ReservationSnapshot{NotActive: true}, nil
			}
		}
	}
	if cached.detached && (!cached.present || cached.result.Unknown) {
		return ipcserver.ReservationSnapshot{Detached: true}, nil
	}
	if !cached.present || cached.result.Unknown {
		return ipcserver.ReservationSnapshot{Unknown: true}, nil
	}
	rows, err := overlayReservationRows(ctx, key.RepoID, cached.result.Reservations, overlay, attached)
	if err != nil {
		return ipcserver.ReservationSnapshot{}, err
	}
	return ipcserver.ReservationSnapshot{
		Reservations: rows, Stale: cached.result.Stale || cached.invalidated, Offline: cached.offline, Detached: cached.detached,
		AsOf: cached.result.AsOf, Generation: cached.result.Generation,
	}, nil
}

func overlayReservationRows(ctx context.Context, repoID string, source []reservationv1.Reservation, overlay reservationLocalOverlay, attached bool) ([]contract.Reservation, error) {
	localStatus := make(map[string]client.StatusEntry)
	localUnknown := false
	activePassports := make(map[string]passport.Passport)
	if attached {
		paths := make([]string, 0, len(source))
		for _, row := range source {
			paths = append(paths, filepath.Join(overlay.wc, filepath.FromSlash(row.Path)))
		}
		if len(paths) > 0 {
			entries, err := overlay.svn.Status(ctx, overlay.wc, paths)
			if err != nil {
				localUnknown = true
			} else {
				for _, entry := range entries {
					localStatus[filepath.ToSlash(filepath.Clean(entry.Path))] = entry
				}
			}
		}
		if overlay.passports != nil {
			for _, item := range overlay.passports.Snapshot() {
				if item.State == passport.StateActive {
					activePassports[filepath.Clean(item.Path)] = item
				}
			}
		}
	}
	rows := make([]contract.Reservation, 0, len(source))
	for _, remote := range source {
		path := filepath.ToSlash(filepath.Clean(filepath.FromSlash(remote.Path)))
		absolute := ""
		activePassport := false
		canRelease := false
		if attached {
			absolute = filepath.Join(overlay.wc, filepath.FromSlash(path))
			item, exists := activePassports[filepath.Clean(absolute)]
			activePassport = exists && item.FencingToken == remote.Token
			_, passportLock := passport.ParseComment(remote.Comment)
			canRelease = overlay.passports == nil || activePassport || !passportLock
		}
		status := localStatus[path]
		localChanges := localUnknown || reservationStatusHasLocalChanges(status)
		rows = append(rows, contract.Reservation{
			RepoID: repoID, WorkingCopy: overlay.wc, Path: path, Token: remote.Token,
			OwnerID: remote.OwnerID, CreatedAt: remote.CreatedAt,
			CanRelease: canRelease, LocalChanges: localChanges,
			ActivePassport: activePassport,
		})
	}
	return rows, nil
}

func reservationStatusHasLocalChanges(entry client.StatusEntry) bool {
	return (entry.Item != "" && entry.Item != "normal" && entry.Item != "none") ||
		(entry.Props != "" && entry.Props != "normal" && entry.Props != "none")
}
