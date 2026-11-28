package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// Hidden dashboards need no pushes. While visible, only proven clock deltas
// may wait. Always resume from the current snapshot, not a saved payload.
type dashboardCadence struct {
	interval                     time.Duration
	hidden, deferred, fullOnShow bool
	last                         time.Time
	timer                        *time.Timer
}

func (c *dashboardCadence) stop() {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}

func (s *GUIService) trackDashboard(host *application.App, w *application.WebviewWindow) {
	s.presentationMu.Lock()
	s.cadence.interval = 5 * time.Second
	s.cadence.hidden = true // until the first native visibility observation
	s.presentationMu.Unlock()
	// Re-read actual native state on the UI thread: delayed show/hide events
	// are hints, never authoritative and never queried per daemon update.
	update := func() { application.InvokeAsync(func() { s.dashboardHidden(!w.IsVisible() || w.IsMinimised()) }) }
	for _, id := range []events.WindowEventType{events.Common.WindowRuntimeReady, events.Common.WindowShow, events.Common.WindowHide, events.Common.WindowMinimise, events.Common.WindowRestore, events.Common.WindowUnMinimise} {
		w.OnWindowEvent(id, func(*application.WindowEvent) { update() })
	}
	// WebKitGTK does not map every window-manager transition to a common event.
	host.Event.On("filees:dashboard-visibility", func(*application.CustomEvent) { update() })
}

func (s *GUIService) dashboardHidden(hidden bool) {
	s.presentationMu.Lock()
	defer s.presentationMu.Unlock()
	c := &s.cadence
	if c.hidden == hidden {
		return
	}
	c.hidden = hidden
	if hidden {
		c.stop()
		return
	}
	if c.deferred || (s.presentationPending && s.Snapshot().Revision > s.presentationRevision) {
		c.fullOnShow = true
		s.emitSnapshotLocked()
	}
}

func (s *GUIService) deferClockLocked() bool {
	c := &s.cadence
	wait := time.Until(c.last.Add(c.interval))
	if wait <= 0 {
		return false
	}
	c.deferred = true
	if c.timer == nil {
		var timer *time.Timer
		timer = time.AfterFunc(wait, func() {
			s.presentationMu.Lock()
			defer s.presentationMu.Unlock()
			if c.timer != timer {
				return
			}
			c.timer = nil
			s.emitSnapshotLocked()
		})
		c.timer = timer
	}
	return true
}

// EmitEvent on a Wails window sets Sender, not the destination. Dispatch the
// full projection to the dashboard itself; other events retain their hooks
// and ordinary application-wide delivery. DispatchWailsEvent may wait for
// the UI thread: never do that inside the presentation lock or UI callback.
type dashboardEmitter struct {
	global   snapshotEmitter
	dispatch func(*application.CustomEvent)
	mu       sync.Mutex
	running  bool
	latest   *application.CustomEvent
}

func (e *dashboardEmitter) Emit(name string, data ...any) bool {
	if name != snapshotEvent {
		return e.global.Emit(name, data...)
	}
	if len(data) != 1 {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.latest = &application.CustomEvent{Name: name, Data: data[0]}
	if !e.running {
		e.running = true
		go e.drain()
	}
	return false // admitted, not acknowledged
}

func (e *dashboardEmitter) drain() {
	for {
		e.mu.Lock()
		event := e.latest
		e.latest = nil
		if event == nil {
			e.running = false
		}
		e.mu.Unlock()
		if event == nil {
			return
		}
		e.dispatch(event)
	}
}

// Logical JSON bytes per admitted event, not Windows pipe/disk bytes.
// Count under the existing presentation lock. Logs never include data values.
type deliveryCounts struct {
	clocks                                                      uint64
	sent, bytes, sizeErrors, cancelled, coalesced, ack, ignored uint64
	fields                                                      *viewFieldMeter
}

func (service *GUIService) startDeliveryMeter(ctx context.Context, out io.Writer, compareFields bool) {
	service.presentationMu.Lock()
	if service.deliveryMeter != nil {
		service.presentationMu.Unlock()
		return
	}
	service.deliveryMeter = new(deliveryCounts)
	if compareFields {
		service.deliveryMeter.fields = &viewFieldMeter{}
	}
	service.presentationMu.Unlock()
	go func() {
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		timer := time.NewTimer(2 * time.Minute)
		defer timer.Stop()
		last := time.Now()
		for {
			stop := false
			select {
			case <-ctx.Done():
				stop = true
			case <-timer.C:
				stop = true
			case <-tick.C:
			}
			service.presentationMu.Lock()
			now := time.Now()
			c := *service.deliveryMeter
			pending := service.presentationPending
			var fields *viewFieldCounts
			if c.fields != nil {
				window := c.fields.counts
				fields = &window
				c.fields.counts = viewFieldCounts{}
			}
			*service.deliveryMeter = deliveryCounts{fields: c.fields}
			if stop {
				service.deliveryMeter = nil
			}
			service.presentationMu.Unlock()
			if fields != nil {
				line, _ := json.Marshal(fields)
				fmt.Fprintf(out, "gui_view_fields utc=%s %s\n", now.UTC().Format(time.RFC3339Nano), line)
			}
			fmt.Fprintf(out, "gui_view_delivery utc=%s ms=%d clocks=%d sent=%d json_bytes=%d size_errors=%d cancelled=%d coalesced=%d ack=%d ignored_ack=%d pending=%t\n",
				now.UTC().Format(time.RFC3339Nano), now.Sub(last).Milliseconds(), c.clocks, c.sent, c.bytes, c.sizeErrors, c.cancelled, c.coalesced, c.ack, c.ignored, pending)
			if stop {
				return
			}
			last = now
		}
	}()
}

type clockProof struct {
	revision, epoch uint64
	digest          [sha256.Size]byte
	rows            []CycleProjection
}

type clockRow struct {
	Index    int             `json:"index"`
	ID       string          `json:"id"`
	ServerID string          `json:"server_id"`
	Cycle    CycleProjection `json:"cycle"`
}

type clockUpdate struct {
	Base        uint64     `json:"clock_base"`
	Revision    uint64     `json:"revision"`
	UptimeSec   int64      `json:"uptime_sec"`
	LastRefresh string     `json:"last_refresh"`
	NextCycleAt string     `json:"next_cycle_at"`
	Rows        []clockRow `json:"clocks"`
}

// Hash everything the browser can see except the explicitly enumerated clocks.
// New fields, phase, row identity/order and action permissions default to full.
func clockPayload(s Snapshot, base *clockProof) (any, *clockProof) {
	if !s.Connected || s.Stale {
		return s, nil
	}
	canonical := s
	canonical.Revision, canonical.UptimeSec, canonical.LastRefresh, canonical.NextCycleAt = 0, 0, "", ""
	canonical.Repositories = slices.Clone(s.Repositories)
	p := &clockProof{revision: s.Revision, epoch: s.connectionEpoch, rows: make([]CycleProjection, len(s.Repositories))}
	for i, row := range s.Repositories {
		p.rows[i] = row.Cycle
		c := &canonical.Repositories[i].Cycle
		c.ID, c.LastTickAt, c.NextTickAt = 0, "", ""
	}
	b, err := json.Marshal(canonical)
	if err != nil {
		return s, nil
	}
	p.digest = sha256.Sum256(b)
	if base == nil || base.epoch != p.epoch || base.revision >= s.Revision || base.digest != p.digest || len(p.rows) != len(base.rows) {
		return s, p
	}
	d := clockUpdate{Base: base.revision, Revision: s.Revision, UptimeSec: s.UptimeSec, LastRefresh: s.LastRefresh, NextCycleAt: s.NextCycleAt, Rows: []clockRow{}}
	for i, c := range p.rows {
		if c != base.rows[i] {
			d.Rows = append(d.Rows, clockRow{Index: i, ID: s.Repositories[i].ID, ServerID: s.Repositories[i].ServerID, Cycle: c})
		}
	}
	return d, p
}

// emitSnapshot gives the browser at most one unacknowledged view.
// Wails' asynchronous event mailbox is unbounded; a timer alone cannot bound
// it when a renderer is slower than the producer or has disappeared. Pending
// updates replace service.snapshot, never accumulate as transport messages.
func (service *GUIService) emitSnapshot() {
	service.presentationMu.Lock()
	defer service.presentationMu.Unlock()
	service.emitSnapshotLocked()
}

func (service *GUIService) emitSnapshotLocked() {
	if service.cadence.hidden {
		service.cadence.deferred = true
		return // no hashing, dispatch or synthetic ACK; the tray observes Go state independently
	}
	if service.presentationPending {
		if m := service.deliveryMeter; m != nil {
			m.coalesced++
		}
		return
	}
	service.mu.RLock()
	emitter, next := service.emitter, service.snapshot
	service.mu.RUnlock()
	if emitter == nil {
		return
	}
	var payload any = next
	var proof *clockProof
	if service.clockEnabled {
		base := service.clockBase
		if service.cadence.fullOnShow {
			base = nil
		}
		payload, proof = clockPayload(next, base)
		if _, delta := payload.(clockUpdate); delta {
			if service.deferClockLocked() {
				return
			}
		}
	}
	service.startDeliveryLocked(next.Revision, proof)
	// Wails returns true when a hook CANCELLED the event, not when the
	// renderer received it. An ordinary false must retain the slot until ACK.
	if cancelled := emitter.Emit(snapshotEvent, payload); cancelled {
		service.presentationPending = false
		service.clockSent = nil
		if m := service.deliveryMeter; m != nil {
			m.cancelled++
		}
	} else if m := service.deliveryMeter; m != nil {
		m.sent++
		_, delta := payload.(clockUpdate)
		if delta {
			m.clocks++
		}
		if b, err := json.Marshal(payload); err == nil {
			m.bytes += uint64(len(b))
			if m.fields != nil {
				if delta {
					b, _ = json.Marshal(next)
				}
				m.fields.observe(b)
			}
		} else {
			m.sizeErrors++
		}
	}
}

func (s *GUIService) startDeliveryLocked(revision uint64, proof *clockProof) {
	c := &s.cadence
	c.stop()
	c.last = time.Now()
	c.deferred, c.fullOnShow = false, false
	s.presentationRevision, s.presentationPending, s.clockSent = revision, true, proof
}

// PullDashboardClock returns a presentation update only if the gesture's
// displayed revision is our exact ACKed base and clocks are the ONLY change.
// This is a real delivery, not an ACK. It cannot rebase a stale mutation.
func (s *GUIService) PullDashboardClock(displayed uint64) any {
	s.presentationMu.Lock()
	defer s.presentationMu.Unlock()
	if s.cadence.hidden || !s.cadence.deferred || s.presentationPending || s.clockBase == nil || s.clockBase.revision != displayed {
		return nil
	}
	next := s.Snapshot()
	payload, proof := clockPayload(next, s.clockBase)
	if _, ok := payload.(clockUpdate); !ok {
		return nil
	}
	s.startDeliveryLocked(next.Revision, proof)
	return payload
}

// AcknowledgeSnapshot is presentation-only: the main browser calls it AFTER
// rendering a view. It cannot acknowledge any daemon mutation, publication,
// action fence or journal record. Internal Snapshot readers do not ACK.
// A reopened browser can ACK its freshly pulled latest view to resume delivery.
func (service *GUIService) AcknowledgeSnapshot(revision uint64) {
	service.acknowledgeView(revision, false)
}

// AcknowledgeClockView opts the dashboard into clock updates after rendering.
func (service *GUIService) AcknowledgeClockView(revision uint64) {
	service.acknowledgeView(revision, true)
}

func (service *GUIService) acknowledgeView(revision uint64, clocks bool) {
	service.presentationMu.Lock()
	service.mu.RLock()
	latest := service.snapshot.Revision
	service.mu.RUnlock()
	if !service.presentationPending || revision < service.presentationRevision || revision > latest {
		if m := service.deliveryMeter; m != nil {
			m.ignored++
		}
		service.presentationMu.Unlock()
		return
	}
	service.presentationPending = false
	service.clockEnabled, service.clockBase = clocks, nil
	if clocks && service.clockSent != nil && revision == service.clockSent.revision {
		service.clockBase = service.clockSent
	}
	service.clockSent = nil
	if m := service.deliveryMeter; m != nil {
		m.ack++
	}
	service.presentationMu.Unlock()
	if revision < latest {
		service.emitSnapshot()
	}
}
