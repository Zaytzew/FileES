package main

import (
	"context"
	"errors"
	"hash/crc32"
	"sort"
	"time"

	"filees/internal/gui/projectionrefresh"
	"filees/pkg/commit"
	"filees/pkg/reposupervisor"
	v1 "filees/pkg/reservation/v1"
	"filees/pkg/reservationclient"
	"filees/pkg/runtime"
	"filees/pkg/talk"
)

// Transient routing, never an authorization cache. All fields under coordinator.mu.
type headLane struct {
	closed   bool
	schedule *projectionrefresh.Scheduler
	subs     map[reposupervisor.Key]*headSub
	servers  map[string]*headServer
	clocks   map[string]headClock
}
type headClock struct {
	interval time.Duration
	stop     context.CancelFunc
}
type headSub struct {
	url      string
	events   chan commit.HeadObservation
	round    uint64
	interval time.Duration
}
type headServer struct {
	legacyUntil, retryAt time.Time
	backoff              time.Duration
	slots                chan struct{}
}
type headFetcher interface {
	FetchHeads(context.Context, v1.HeadRequest, string, string, string) (v1.HeadResponse, error)
}

func newHeadLane(ctx context.Context, c *reservationProjectionCoordinator) *headLane {
	h := &headLane{subs: map[reposupervisor.Key]*headSub{}, servers: map[string]*headServer{}, clocks: map[string]headClock{}}
	h.schedule = projectionrefresh.New(ctx, func(ctx context.Context, id string) {
		// Collapse the independently starting working copies into an initial batch.
		select {
		case <-ctx.Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
		c.refreshHeads(ctx, id)
	})
	return h
}
func (c *reservationProjectionCoordinator) invalidateHeadsLocked(id string) {
	if c.heads != nil {
		if old := c.heads.servers[id]; old != nil {
			// Fence the result and negotiation without granting two extra
			// legacy slots while pre-change network probes are still exiting.
			c.heads.servers[id] = &headServer{slots: old.slots}
		}
	}
}

// The service-view refresh may be much slower than WC polling. Use the shortest
// attached poll interval, not the profile's view interval.
func (c *reservationProjectionCoordinator) headClockLocked(id string) {
	h := c.heads
	if h.closed {
		return
	}
	var interval time.Duration
	for k, s := range h.subs {
		if k.ServerID == id && (interval == 0 || s.interval < interval) {
			interval = s.interval
		}
	}
	old := h.clocks[id]
	if old.interval == interval {
		return
	}
	if old.stop != nil {
		old.stop()
		delete(h.clocks, id)
	}
	if interval == 0 {
		return
	}
	ctx, stop := context.WithCancel(c.ctx)
	h.clocks[id] = headClock{interval, stop}
	runtime.Go(ctx, func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.schedule.Poll(id)
			}
		}
	})
}
func (c *reservationProjectionCoordinator) subscribeHeads(k reposupervisor.Key, url string, interval time.Duration) (<-chan commit.HeadObservation, func()) {
	h := c.heads
	if h == nil {
		return nil, func() {}
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	s := &headSub{url: url, interval: interval, events: make(chan commit.HeadObservation, 1)}
	c.mu.Lock()
	h.subs[k] = s
	c.headClockLocked(k.ServerID)
	c.mu.Unlock()
	h.schedule.Schedule(k.ServerID)
	return s.events, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if h.subs[k] == s {
			delete(h.subs, k)
			c.headClockLocked(k.ServerID)
		}
	}
}
func (c *reservationProjectionCoordinator) refreshHeads(ctx context.Context, id string) {
	leave, err := runtime.EnterOperation(ctx)
	if err != nil {
		return
	}
	defer leave()
	c.mu.Lock()
	h := c.heads
	p := c.profiles[id]
	v := c.views[id]
	if p.ClientID == "" || p.ClientID != v.ClientID || c.paused[id] || c.detached[id] || c.viewEpochs[id] != c.profileEpochs[id] {
		c.mu.Unlock()
		return
	}
	server := h.servers[id]
	if server == nil {
		server = &headServer{slots: make(chan struct{}, 2)}
		h.servers[id] = server
	}
	if time.Now().Before(server.retryAt) {
		c.mu.Unlock()
		return
	}
	legacy := time.Now().Before(server.legacyUntil)
	interval := h.clocks[id].interval
	var ids []string
	subs := map[string]*headSub{}
	rounds := map[string]uint64{}
	for _, repo := range v.Repositories {
		sub := h.subs[reposupervisor.Key{ServerID: id, RepoID: repo.RepoID}]
		if sub == nil || sub.url != repo.URL || repo.State != "active" || repo.Access != "rw" {
			continue
		}
		sub.round++
		rounds[repo.RepoID] = sub.round
		ids = append(ids, repo.RepoID)
		subs[repo.RepoID] = sub
	}
	c.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	sort.Strings(ids)
	if interval <= 0 {
		interval = 30 * time.Second
	}
	scope := v1.BatchScope(id, v)
	var reader headFetcher
	fail := func(err error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ctx.Err() == nil && h.servers[id] == server {
			if server.backoff == 0 {
				server.backoff = interval
			} else {
				server.backoff *= 2
			}
			if server.backoff > 2*time.Minute {
				server.backoff = 2 * time.Minute
			}
			server.retryAt = time.Now().Add(server.backoff)
			talk.With("heads").Warnf("server %s: HEAD batch deferred: %v", id, err)
		}
	}
	if !legacy {
		f, err := c.newClient(p)
		if err != nil {
			fail(err)
			return
		}
		var ok bool
		reader, ok = f.(headFetcher)
		if !ok {
			return
		}
	}
	for start := 0; start < len(ids); start += v1.HeadBatchSize {
		group := ids[start:min(start+v1.HeadBatchSize, len(ids))]
		var rows []v1.HeadEntry
		if !legacy {
			req := v1.HeadRequest{Schema: v1.HeadSchema, Scope: scope, IDs: group}
			// A configured short poll interval is not an SSH timeout.
			requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			r, err := reader.FetchHeads(requestCtx, req, id, p.ClientID, v.RealmID)
			cancel()
			if errors.Is(err, reservationclient.ErrBatchUnsupported) && ctx.Err() == nil {
				legacy = true
			} else if err != nil {
				fail(err)
				return
			} else {
				rows = r.Entries
			}
		}
		c.mu.Lock()
		if ctx.Err() != nil || h.servers[id] != server || c.paused[id] || c.detached[id] {
			c.mu.Unlock()
			return
		}
		server.retryAt = time.Time{}
		server.backoff = 0
		until := time.Now().Add(interval)
		if legacy && !time.Now().Before(server.legacyUntil) {
			server.legacyUntil = time.Now().Add(15 * time.Minute)
		}
		for i, rid := range group {
			k := reposupervisor.Key{ServerID: id, RepoID: rid}
			s := subs[rid]
			round := rounds[rid]
			if h.subs[k] != s {
				continue
			}
			oldServer := legacy
			obs := commit.HeadObservation{Current: func() bool {
				c.mu.RLock()
				defer c.mu.RUnlock()
				if c.ctx.Err() != nil || c.paused[id] || c.detached[id] || h.servers[id] != server || h.subs[k] != s {
					return false
				}
				if oldServer {
					return time.Now().Before(server.legacyUntil)
				}
				return s.round == round && time.Now().Before(until)
			}}
			if legacy {
				delay := time.Duration(uint64(crc32.ChecksumIEEE([]byte(rid))) % uint64(max(time.Millisecond, interval/4)))
				obs.LegacySlot = func(ctx context.Context) (func(), bool) {
					select {
					case <-ctx.Done():
						return nil, false
					case <-time.After(delay):
					}
					select {
					case <-ctx.Done():
						return nil, false
					case server.slots <- struct{}{}:
						return func() { <-server.slots }, true
					}
				}
			} else {
				if i >= len(rows) || rows[i].ID != rid || rows[i].Revision == nil {
					continue
				}
				obs.UUID = rows[i].UUID
				obs.Revision = *rows[i].Revision
			}
			select {
			case <-s.events:
			default:
			}
			s.events <- obs
		}
		c.mu.Unlock()
	}
}
