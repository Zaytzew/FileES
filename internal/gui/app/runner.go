package app

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"filees/internal/gui/projectionmirror"
	contract "filees/pkg/contract/v1"
)

// Clock abstracts timers so reconnect, debounce and periodic refresh are
// deterministic in tests.
type Clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) clockTimer
}

type clockTimer interface {
	Stop() bool
}

type realClock struct{}

func (realClock) Now() time.Time                                 { return time.Now() }
func (realClock) AfterFunc(d time.Duration, f func()) clockTimer { return time.AfterFunc(d, f) }

// BackoffSequence returns successive wait durations for reconnect attempts.
type BackoffSequence interface {
	Next() time.Duration
	Reset()
}

// ExponentialBackoff steps through a fixed series of durations, then holds the last.
type ExponentialBackoff struct {
	steps []time.Duration
	idx   int
	mu    sync.Mutex
}

// DefaultBackoff returns the backoff from gui-assumptions: 1s→2s→5s→10s→30s.
func DefaultBackoff() *ExponentialBackoff {
	return &ExponentialBackoff{
		steps: []time.Duration{
			1 * time.Second, 2 * time.Second, 5 * time.Second,
			10 * time.Second, 30 * time.Second,
		},
	}
}

func (b *ExponentialBackoff) Next() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.steps[b.idx]
	if b.idx < len(b.steps)-1 {
		b.idx++
	}
	return d
}

func (b *ExponentialBackoff) Reset() {
	b.mu.Lock()
	b.idx = 0
	b.mu.Unlock()
}

// Config holds all dependencies injected into the App.
type Config struct {
	Client   DaemonClient
	OnChange func(ViewModel) // called from event loop on every state change

	// Overridable for tests.
	Clock              Clock
	Backoff            BackoffSequence
	Debounce           time.Duration // event coalescing window; default 150ms
	Periodic           time.Duration // full refresh interval; default 30s; negative disables it
	Mirror             *projectionmirror.Store
	OfflineActivations []contract.ActivationStatus
}

// App is the GUI presentation model. Call Run to start the event loop.
// All state mutations and session-generation comparisons happen in that loop.
type App struct {
	cfg   Config
	msgCh chan appMsg
	once  sync.Once
}

// Reconnect requests an immediate fresh daemon session. It is safe to call
// from UI goroutines; all cancellation and state changes happen in the event
// loop. A duplicate request may be coalesced when the message queue is full.
func (a *App) Reconnect() {
	select {
	case a.msgCh <- msgManualReconnect{}:
	default:
	}
}

// Refresh requests an immediate full snapshot without tearing down the live
// daemon session. Mutation actions use it to reflect new lock reservations in
// the tray before the periodic refresh interval expires.
func (a *App) Refresh() {
	select {
	case a.msgCh <- msgRefreshNow{}:
	default:
	}
}

// StartAction projects a user gesture immediately. The action remains visible
// until FinishAction cancels/fails it or AwaitActionProjection fences it to a
// full snapshot started after the daemon accepted the mutation.
func (a *App) StartAction(action PendingAction) bool {
	select {
	case a.msgCh <- msgActionStart{action: action}:
		return true
	default:
		return false
	}
}

func (a *App) AwaitActionProjection(id string) {
	select {
	case a.msgCh <- msgActionAwait{id: id}:
	default:
	}
}

func (a *App) FinishAction(id string) {
	select {
	case a.msgCh <- msgActionFinish{id: id}:
	default:
	}
}

// New creates an App. cfg.Client must be non-nil.
func New(cfg Config) *App {
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	if cfg.Backoff == nil {
		cfg.Backoff = DefaultBackoff()
	}
	if cfg.Debounce == 0 {
		cfg.Debounce = 150 * time.Millisecond
	}
	if cfg.Periodic == 0 {
		cfg.Periodic = 30 * time.Second
	}
	return &App{cfg: cfg, msgCh: make(chan appMsg, 64)}
}

func (a *App) saveReservationMirror(serverID string, result contract.RepoReservationListResult) {
	if a.cfg.Mirror == nil || serverID == "" {
		return
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return
	}
	_ = a.cfg.Mirror.Save(serverID, a.cfg.Clock.Now(), raw)
}

// loadOfflineMirrors seeds only presentation data that can be honestly
// reconstructed without the daemon. Global Connected remains false, so the
// reducer and frontend classify every restored server as unverified rather
// than claiming the remote endpoint itself is offline.
func (a *App) loadOfflineMirrors(state appState) appState {
	if a.cfg.Mirror == nil || len(a.cfg.OfflineActivations) == 0 {
		return state
	}
	state.system.Activations = append([]contract.ActivationStatus(nil), a.cfg.OfflineActivations...)
	state.serverOrder = make([]string, 0, len(a.cfg.OfflineActivations))
	for _, activation := range a.cfg.OfflineActivations {
		state.serverOrder = append(state.serverOrder, activation.ServerID)
		entry, ok, err := a.cfg.Mirror.Load(activation.ServerID)
		if err != nil || !ok {
			state.serverReservationsKnown[activation.ServerID] = false
			continue
		}
		var result contract.RepoReservationListResult
		if err := json.Unmarshal(entry.Payload, &result); err != nil || result.ServerID != activation.ServerID {
			state.serverReservationsKnown[activation.ServerID] = false
			continue
		}
		// The list call answered successfully. Individual unknown sources are
		// preserved below and aggregated separately; they do not erase the fact
		// that the server inventory itself is known.
		state.serverReservationsKnown[activation.ServerID] = true
		state.reservationSources[activation.ServerID] = append([]contract.ReservationSource(nil), result.Sources...)
		state.reservations[activation.ServerID] = len(result.Reservations)
		for _, reservation := range result.Reservations {
			state.repoReservations[reservationKey(activation.ServerID, reservation.RepoID)]++
			state.reservationItems = append(state.reservationItems, projectReservation(activation.ServerID, reservation))
		}
		if entry.ReceivedAt.After(state.refreshed) {
			state.refreshed = entry.ReceivedAt
		}
	}
	state.connected = false
	state.stale = true
	return state
}

// Run starts the event loop. Blocks until ctx is cancelled. Safe to call once.
func (a *App) Run(ctx context.Context) {
	a.once.Do(func() { a.loop(ctx) })
}

// --- message types (sealed; only sent to msgCh) ---

type appMsg interface{ sealed() }

type msgConnected struct {
	gen  int
	caps []string
}
type msgDisconnected struct{ gen int }
type msgReconnect struct{ gen int }
type msgManualReconnect struct{}
type msgPeriodic struct{}
type msgImportProgress struct{}
type msgRefreshNow struct{}
type msgActionStart struct{ action PendingAction }
type msgActionAwait struct{ id string }
type msgActionFinish struct{ id string }
type msgFullSnapshot struct {
	gen                     int
	system                  contract.SystemStatusResult
	summaries               []contract.RepoSummary
	statuses                []contract.RepoStatus
	errors                  []contract.ErrorRecord
	activity                []contract.ActivityRecord
	sessions                []contract.SessionRecord
	reservationCounts       map[string]int
	repoReservationCounts   map[string]int
	reservations            []Reservation
	serverReservationsKnown map[string]bool
	reservationSources      map[string][]contract.ReservationSource
	notices                 []contract.Notice
	publicShares            []contract.PublicShareSummary
	publicSharesKnown       bool
	publicSharesLoading     bool
	publicSharesStale       bool
	refreshed               time.Time
	actionFences            []string
}
type msgPartialSnapshots struct {
	gen      int
	statuses []contract.RepoStatus
}
type msgRefreshInventory struct {
	gen       int
	system    contract.SystemStatusResult
	summaries []contract.RepoSummary
}
type msgRefreshProgress struct {
	gen      int
	statuses []contract.RepoStatus
}
type msgEvent struct {
	gen int
	ev  contract.Event
}
type msgFlushDirty struct{ gen int }
type msgActivityRefresh struct{ gen int }

func (msgConnected) sealed()        {}
func (msgDisconnected) sealed()     {}
func (msgReconnect) sealed()        {}
func (msgManualReconnect) sealed()  {}
func (msgPeriodic) sealed()         {}
func (msgImportProgress) sealed()   {}
func (msgRefreshNow) sealed()       {}
func (msgActionStart) sealed()      {}
func (msgActionAwait) sealed()      {}
func (msgActionFinish) sealed()     {}
func (msgFullSnapshot) sealed()     {}
func (msgPartialSnapshots) sealed() {}
func (msgRefreshInventory) sealed() {}
func (msgRefreshProgress) sealed()  {}
func (msgEvent) sealed()            {}
func (msgFlushDirty) sealed()       {}
func (msgActivityRefresh) sealed()  {}

// --- event loop ---

func (a *App) loop(ctx context.Context) {
	state := newAppState()
	state = a.loadOfflineMirrors(state)

	var (
		connectGen     int
		currentCancel  context.CancelFunc
		currentSesCtx  context.Context
		reconnectTimer clockTimer
		periodicTimer  clockTimer
		importTimer    clockTimer
		debounceTimer  clockTimer
		activityTimer  clockTimer
		activityNext   time.Time

		refreshInFlight      bool
		fullPending          bool
		dirtyRepos           = make(map[string]bool)
		actionFencesPending  = make(map[string]bool)
		actionFencesInFlight []string
	)

	send := func(m appMsg) {
		select {
		case a.msgCh <- m:
		case <-ctx.Done():
		}
	}

	notify := func() {
		if a.cfg.OnChange != nil {
			a.cfg.OnChange(state.viewModel())
		}
	}
	if len(state.system.Activations) > 0 {
		notify()
	}

	stopTimer := func(timer *clockTimer) {
		if *timer != nil {
			(*timer).Stop()
			*timer = nil
		}
	}

	var schedulePeriodic func()
	var scheduleImportProgress func()
	scheduleImportProgress = func() {
		importTimer = a.cfg.Clock.AfterFunc(2*time.Second, func() { send(msgImportProgress{}) })
	}
	schedulePeriodic = func() {
		if a.cfg.Periodic < 0 || ctx.Err() != nil {
			return
		}
		periodicTimer = a.cfg.Clock.AfterFunc(a.cfg.Periodic, func() {
			send(msgPeriodic{})
		})
	}

	var launchFullRefresh func()
	var launchDirtyRefresh func()
	var finishRefresh func()

	launchFullRefresh = func() {
		if currentSesCtx == nil {
			return
		}
		if refreshInFlight {
			fullPending = true
			return
		}

		refreshInFlight = true
		fullPending = false
		dirtyRepos = make(map[string]bool)
		stopTimer(&debounceTimer)
		sesCtx := currentSesCtx
		gen := connectGen
		includeErrors := state.caps[contract.CapErrorList]
		includeActivity := state.caps[contract.CapRepoActivity]
		includeReservations := state.caps[contract.CapRepoReservationList]
		includeNotices := state.caps[contract.CapNoticeList]
		includePublicShares := state.caps[contract.CapRepoPublicShareList]
		includeImportProgress := state.caps[contract.CapRepoLifecycleStatus]
		fences := make([]string, 0, len(actionFencesPending))
		for id := range actionFencesPending {
			fences = append(fences, id)
		}
		actionFencesPending = make(map[string]bool)
		actionFencesInFlight = fences

		go func() {
			system, err := a.cfg.Client.SystemStatus(sesCtx)
			if err != nil {
				a.sendSessionFailure(sesCtx, gen, send)
				return
			}
			list, err := a.cfg.Client.RepoList(sesCtx)
			if err != nil {
				a.sendSessionFailure(sesCtx, gen, send)
				return
			}

			send(msgRefreshInventory{gen: gen, system: *system, summaries: list.Repos})
			statuses := make([]contract.RepoStatus, 0, len(list.Repos))
			batchStart := 0
			lastProgress := a.cfg.Clock.Now()
			for index, repo := range list.Repos {
				status, err := a.cfg.Client.RepoStatus(sesCtx, repo.ID)
				if err != nil {
					a.sendSessionFailure(sesCtx, gen, send)
					return
				}
				statuses = append(statuses, a.withImportProgress(sesCtx, repo, *status, includeImportProgress))
				// First result immediately, then bounded batches. Do not wait for
				// all repositories, public links or lock inventories to render.
				if index == 0 || index == len(list.Repos)-1 || a.cfg.Clock.Now().Sub(lastProgress) >= 50*time.Millisecond {
					send(msgRefreshProgress{gen: gen, statuses: append([]contract.RepoStatus(nil), statuses[batchStart:]...)})
					batchStart, lastProgress = len(statuses), a.cfg.Clock.Now()
				}
			}
			var errors []contract.ErrorRecord
			if includeErrors {
				result, err := a.cfg.Client.ErrorList(sesCtx, contract.ErrorListPayload{Limit: 20})
				if err != nil {
					a.sendSessionFailure(sesCtx, gen, send)
					return
				}
				errors = result.Errors
			}
			var activityRecords []contract.ActivityRecord
			var sessionRecords []contract.SessionRecord
			if includeActivity {
				result, err := a.cfg.Client.RepoActivity(sesCtx, 20)
				if err != nil {
					a.sendSessionFailure(sesCtx, gen, send)
					return
				}
				activityRecords = result.Entries
				sessionRecords = result.Sessions
			}
			reservationCounts := make(map[string]int)
			repoReservationCounts := make(map[string]int)
			reservations := make([]Reservation, 0)
			serverReservationsKnown := make(map[string]bool, len(system.Activations))
			reservationSources := make(map[string][]contract.ReservationSource, len(system.Activations))
			if includeReservations {
				for _, activation := range system.Activations {
					result, err := a.cfg.Client.RepoReservationList(sesCtx, activation.ServerID)
					if err != nil {
						// The inventory is supplemental presentation data. A
						// temporary failure must not take down the primary GUI
						// session; keep the header action safely disabled instead.
						serverReservationsKnown[activation.ServerID] = false
						continue
					}
					// A successful response makes the server inventory known. Source
					// freshness remains a separate, explicitly projected dimension.
					serverReservationsKnown[activation.ServerID] = true
					reservationSources[activation.ServerID] = append([]contract.ReservationSource(nil), result.Sources...)
					a.saveReservationMirror(activation.ServerID, *result)
					reservationCounts[activation.ServerID] = len(result.Reservations)
					for _, reservation := range result.Reservations {
						repoReservationCounts[reservationKey(activation.ServerID, reservation.RepoID)]++
						reservations = append(reservations, projectReservation(activation.ServerID, reservation))
					}
				}
			}
			var notices []contract.Notice
			if includeNotices {
				result, err := a.cfg.Client.NoticeList(sesCtx)
				if err != nil {
					a.sendSessionFailure(sesCtx, gen, send)
					return
				}
				notices = result.Notices
			}
			var publicShares []contract.PublicShareSummary
			publicSharesKnown := false
			publicSharesLoading := false
			publicSharesStale := true
			if includePublicShares {
				// The aggregate command was added after the per-repository
				// capability. Older daemons legitimately advertise the latter
				// but reject list-all, so this supplemental presenter must not
				// tear down an otherwise healthy GUI session.
				if result, err := a.cfg.Client.PublicShareListAll(sesCtx); err == nil {
					publicShares = result.Shares
					publicSharesKnown = len(result.Shares) > 0 || result.AsOf != "" || !result.Stale
					publicSharesLoading = result.Loading
					publicSharesStale = result.Stale
				}
			}
			if sesCtx.Err() == nil {
				send(msgFullSnapshot{gen: gen, system: *system, summaries: list.Repos,
					statuses: statuses, errors: errors, activity: activityRecords, sessions: sessionRecords,
					reservationCounts: reservationCounts, repoReservationCounts: repoReservationCounts,
					reservations: reservations, serverReservationsKnown: serverReservationsKnown,
					reservationSources: reservationSources,
					notices:            notices, publicShares: publicShares, publicSharesKnown: publicSharesKnown, publicSharesLoading: publicSharesLoading, publicSharesStale: publicSharesStale,
					refreshed: a.cfg.Clock.Now(), actionFences: fences})
			}
		}()
	}

	launchDirtyRefresh = func() {
		if currentSesCtx == nil || refreshInFlight || len(dirtyRepos) == 0 {
			return
		}
		refreshInFlight = true
		ids := make([]string, 0, len(dirtyRepos))
		summaries := make(map[string]contract.RepoSummary, len(dirtyRepos))
		for id := range dirtyRepos {
			ids = append(ids, id)
			summaries[id] = state.summaries[id]
		}
		includeImportProgress := state.caps[contract.CapRepoLifecycleStatus]
		dirtyRepos = make(map[string]bool)
		sesCtx := currentSesCtx
		gen := connectGen

		go func() {
			statuses := make([]contract.RepoStatus, 0, len(ids))
			for _, id := range ids {
				status, err := a.cfg.Client.RepoStatus(sesCtx, id)
				if err != nil {
					a.sendSessionFailure(sesCtx, gen, send)
					return
				}
				statuses = append(statuses, a.withImportProgress(sesCtx, summaries[id], *status, includeImportProgress))
			}
			if sesCtx.Err() == nil {
				send(msgPartialSnapshots{gen: gen, statuses: statuses})
			}
		}()
	}

	finishRefresh = func() {
		refreshInFlight = false
		actionFencesInFlight = nil
		if fullPending {
			launchFullRefresh()
			return
		}
		if len(dirtyRepos) > 0 && debounceTimer == nil {
			launchDirtyRefresh()
		}
	}
	// Activity is an invalidation, not one full inventory per changed path.
	// Keep the leading refresh responsive and one trailing refresh per second.
	requestActivityRefresh := func() {
		now := a.cfg.Clock.Now()
		if !now.Before(activityNext) {
			stopTimer(&activityTimer)
			activityNext = now.Add(time.Second)
			launchFullRefresh()
		} else if activityTimer == nil {
			gen := connectGen
			activityTimer = a.cfg.Clock.AfterFunc(activityNext.Sub(now), func() { send(msgActivityRefresh{gen: gen}) })
		}
	}

	scheduleReconnect := func(gen int) {
		stopTimer(&reconnectTimer)
		delay := a.cfg.Backoff.Next()
		reconnectTimer = a.cfg.Clock.AfterFunc(delay, func() {
			send(msgReconnect{gen: gen})
		})
	}

	connect := func() {
		stopTimer(&reconnectTimer)
		connectGen++
		gen := connectGen
		if currentCancel != nil {
			currentCancel()
		}
		sesCtx, sesCancel := context.WithCancel(ctx)
		currentCancel = sesCancel
		currentSesCtx = sesCtx

		go func() {
			hello, err := a.cfg.Client.Hello(sesCtx)
			if err != nil {
				a.sendSessionFailure(sesCtx, gen, send)
				return
			}

			var events <-chan contract.Event
			if hasCap(hello.Capabilities, contract.CapEventsSubscribe) {
				events, err = a.cfg.Client.Subscribe(sesCtx)
				if err != nil {
					a.sendSessionFailure(sesCtx, gen, send)
					return
				}
			}

			send(msgConnected{gen: gen, caps: hello.Capabilities})
			if events != nil {
				a.drainEvents(sesCtx, gen, events, send)
				if sesCtx.Err() == nil {
					send(msgDisconnected{gen: gen})
				}
			}
		}()
	}

	schedulePeriodic()
	scheduleImportProgress()
	connect()

	defer func() {
		if currentCancel != nil {
			currentCancel()
		}
		stopTimer(&reconnectTimer)
		stopTimer(&periodicTimer)
		stopTimer(&importTimer)
		stopTimer(&debounceTimer)
		stopTimer(&activityTimer)
	}()

	for {
		select {
		case <-ctx.Done():
			return

		case raw := <-a.msgCh:
			switch msg := raw.(type) {
			case msgManualReconnect:
				stopTimer(&activityTimer)
				activityNext = time.Time{}
				for _, id := range actionFencesInFlight {
					actionFencesPending[id] = true
				}
				actionFencesInFlight = nil
				stopTimer(&reconnectTimer)
				if currentCancel != nil {
					currentCancel()
				}
				currentCancel = nil
				currentSesCtx = nil
				refreshInFlight = false
				fullPending = false
				dirtyRepos = make(map[string]bool)
				stopTimer(&debounceTimer)
				a.cfg.Backoff.Reset()
				state = state.applyDisconnected()
				notify()
				connect()

			case msgReconnect:
				if msg.gen == connectGen && currentSesCtx == nil {
					connect()
				}

			case msgConnected:
				if msg.gen != connectGen || currentSesCtx == nil {
					break
				}
				state = state.applyConnected(msg.caps)
				notify()
				launchFullRefresh()

			case msgDisconnected:
				if msg.gen != connectGen || currentSesCtx == nil {
					break
				}
				if currentCancel != nil {
					currentCancel()
				}
				for _, id := range actionFencesInFlight {
					actionFencesPending[id] = true
				}
				actionFencesInFlight = nil
				currentCancel = nil
				currentSesCtx = nil
				refreshInFlight = false
				fullPending = false
				dirtyRepos = make(map[string]bool)
				stopTimer(&debounceTimer)
				stopTimer(&activityTimer)
				activityNext = time.Time{}
				// Register the timer before publishing disconnected, so observers
				// using a fake clock cannot advance before it exists.
				scheduleReconnect(msg.gen)
				state = state.applyDisconnected()
				notify()

			case msgRefreshInventory:
				if msg.gen != connectGen || currentSesCtx == nil {
					break
				}
				state = state.applyRefreshInventory(msg.system, msg.summaries)
				notify()

			case msgRefreshProgress:
				if msg.gen != connectGen || currentSesCtx == nil {
					break
				}
				state = state.applyRefreshProgress(msg.statuses)
				notify() // Neither finishRefresh nor confirmPendingActions here.

			case msgFullSnapshot:
				if msg.gen != connectGen || currentSesCtx == nil {
					break
				}
				state = state.applyFullSnapshot(msg.system, msg.summaries, msg.statuses, msg.errors, msg.activity, msg.reservationCounts, msg.repoReservationCounts, msg.reservations, msg.serverReservationsKnown, msg.reservationSources, msg.notices, msg.publicShares, msg.publicSharesKnown, msg.refreshed)
				state.sessions = append([]contract.SessionRecord(nil), msg.sessions...)
				state.publicSharesLoading = msg.publicSharesLoading
				state.publicSharesStale = msg.publicSharesStale
				var waiting []string
				state, waiting = state.confirmPendingActions(msg.actionFences)
				for _, id := range waiting {
					actionFencesPending[id] = true
				}
				a.cfg.Backoff.Reset()
				notify()
				finishRefresh()

			case msgPartialSnapshots:
				if msg.gen != connectGen || currentSesCtx == nil {
					break
				}
				state = state.applySnapshots(msg.statuses)
				notify()
				finishRefresh()

			case msgEvent:
				if msg.gen != connectGen || currentSesCtx == nil {
					break
				}
				var needsResync bool
				var dirtyID string
				state, needsResync, dirtyID = state.applyEvent(msg.ev)
				if needsResync {
					state = state.applyStale()
					notify()
					launchFullRefresh()
					break
				}
				if msg.ev.Type == contract.EvActivityChanged {
					requestActivityRefresh()
					break
				}
				if dirtyID == "" {
					launchFullRefresh()
					break
				}
				dirtyRepos[dirtyID] = true
				if debounceTimer == nil {
					gen := connectGen
					debounceTimer = a.cfg.Clock.AfterFunc(a.cfg.Debounce, func() {
						send(msgFlushDirty{gen: gen})
					})
				}

			case msgActivityRefresh:
				if msg.gen != connectGen || currentSesCtx == nil || activityTimer == nil {
					break
				}
				activityTimer = nil
				activityNext = a.cfg.Clock.Now().Add(time.Second)
				launchFullRefresh()

			case msgFlushDirty:
				if msg.gen != connectGen || currentSesCtx == nil {
					break
				}
				debounceTimer = nil
				launchDirtyRefresh()

			case msgPeriodic:
				periodicTimer = nil
				if currentSesCtx != nil {
					launchFullRefresh()
				}
				schedulePeriodic()

			case msgImportProgress:
				importTimer = nil
				if currentSesCtx != nil && state.caps[contract.CapRepoLifecycleStatus] {
					for id, repo := range state.summaries {
						if importProgressCandidate(repo) {
							dirtyRepos[id] = true
						}
					}
					launchDirtyRefresh()
				}
				scheduleImportProgress()

			case msgRefreshNow:
				launchFullRefresh()

			case msgActionStart:
				state = state.startPendingAction(msg.action)
				notify()

			case msgActionAwait:
				if _, exists := state.pendingActions[msg.id]; exists {
					state = state.awaitPendingAction(msg.id)
					if _, stillPending := state.pendingActions[msg.id]; !stillPending {
						delete(actionFencesPending, msg.id)
						notify()
						break
					}
					actionFencesPending[msg.id] = true
					notify()
					launchFullRefresh()
				}

			case msgActionFinish:
				state = state.finishPendingActions([]string{msg.id})
				delete(actionFencesPending, msg.id)
				notify()
			}
		}
	}
}

func (a *App) sendSessionFailure(sesCtx context.Context, gen int, send func(appMsg)) {
	if sesCtx.Err() == nil {
		send(msgDisconnected{gen: gen})
	}
}

func (a *App) drainEvents(sesCtx context.Context, gen int, events <-chan contract.Event, send func(appMsg)) {
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return
			}
			send(msgEvent{gen: gen, ev: ev})
		case <-sesCtx.Done():
			return
		}
	}
}

func hasCap(caps []string, capability string) bool {
	for _, candidate := range caps {
		if candidate == capability {
			return true
		}
	}
	return false
}

func importProgressCandidate(repo contract.RepoSummary) bool {
	return !repo.Attached && !repo.ServerDeleted && repo.LocalPath != "" && repo.LifecycleOperationID != "" &&
		(repo.LocalCopy == nil || repo.LocalCopy.Lifecycle == "repository_created")
}

// The create dialog is not the owner of an import: retry, GUI restart and
// closing the dialog must leave the dashboard able to observe the same work.
// Read only local daemon state; never restart or retry the operation here.
func (a *App) withImportProgress(ctx context.Context, repo contract.RepoSummary, status contract.RepoStatus, enabled bool) contract.RepoStatus {
	client, ok := a.cfg.Client.(interface {
		RepoLifecycleStatus(context.Context, string) (*contract.RepoLifecycleResult, error)
	})
	if !enabled || !ok || !importProgressCandidate(repo) {
		return status
	}
	result, err := client.RepoLifecycleStatus(ctx, repo.LifecycleOperationID)
	if err != nil || result == nil || result.OperationID != repo.LifecycleOperationID || result.RepoID != repo.ID || result.ServerID != repo.ServerID || result.LastError != "" || result.State != "repository_created" || result.ImportProgress == nil {
		return status // unavailable is not completion, and must not break the GUI session
	}
	progress := *result.ImportProgress
	status.PublishProgress = &progress
	return status
}
