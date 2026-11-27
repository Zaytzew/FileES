package main

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	guiapp "filees/internal/gui/app"
	"github.com/wailsapp/wails/v3/pkg/application"
)

type deliveryLine chan string

type capturePresentation struct{ data any }

func (c *capturePresentation) Emit(_ string, data ...any) bool { c.data = data[0]; return false }

func TestClockDeliveryOnlyOnExactAcknowledgedLineage(t *testing.T) {
	s := newGUIService(nil)
	e := &capturePresentation{}
	s.emitter = e
	s.snapshot = Snapshot{Connected: true, Repositories: []RepoProjection{{ID: "one", ServerID: "s"}}}
	send := func(delta bool, base uint64) {
		t.Helper()
		s.snapshot.Revision++
		s.emitSnapshot()
		d, ok := e.data.(clockUpdate)
		if ok != delta || (ok && (d.Base != base || d.Revision != s.snapshot.Revision)) {
			t.Fatalf("unexpected packet %T base=%d, revision=%d", e.data, d.Base, s.snapshot.Revision)
		}
	}
	send(false, 0)
	s.AcknowledgeClockView(1)
	send(false, 0)
	s.AcknowledgeClockView(2)
	s.snapshot.Repositories[0].Cycle.ID = 77
	send(true, 2)
	if r := e.data.(clockUpdate).Rows; len(r) != 1 || r[0].Cycle.ID != 77 || r[0].ID != "one" {
		t.Fatal(r)
	}
	s.AcknowledgeClockView(2) // late ACK is not proof of v3
	if !s.presentationPending {
		t.Fatal("invalid ACK released delivery")
	}
	s.AcknowledgeClockView(3)
	s.snapshot.Repositories[0].Cycle.Phase = "running"
	send(false, 0)
	s.AcknowledgeClockView(4)
	s.snapshot.Repositories[0].CanPause = true
	send(false, 0)
	s.AcknowledgeClockView(5)
	s.snapshot.Repositories[0].PendingFiles++
	send(false, 0)
	s.AcknowledgeClockView(6)
	s.snapshot.connectionEpoch++
	send(false, 0)
	s.AcknowledgeClockView(7)
	send(true, 7)
	s.snapshot.Revision++ // bootstrap pulled a newer full state
	s.AcknowledgeClockView(9)
	send(false, 0)
	s.AcknowledgeSnapshot(10)
	send(false, 0)
	s.AcknowledgeClockView(11)
	s.snapshot.Stale = true
	send(false, 0)
	s.AcknowledgeClockView(12)
	s.snapshot.Stale = false
	send(false, 0)
}

func TestViewFieldMeterCountsTransitionsWithoutValues(t *testing.T) {
	m := viewFieldMeter{}
	s := Snapshot{Repositories: []RepoProjection{{ID: "PRIVATE-ID"}, {ID: "PRIVATE-ID-2"}}}
	emit := func() {
		t.Helper()
		b, e := json.Marshal(s)
		if e != nil {
			t.Fatal(e)
		}
		m.observe(b)
	}
	emit()
	emit()
	s.Revision++
	emit()
	s.Revision++
	s.Repositories[0].Cycle.ID++
	s.Repositories[1].Cycle.ID++
	emit()
	s.Repositories[0].Cycle.Phase = "PRIVATE-PHASE"
	emit()
	s.Repositories[1].PendingFiles = 3
	s.LastRefresh = "PRIVATE-TIME"
	emit()
	c := m.counts
	if c.Baseline != 1 || c.Invalid != 0 || c.Identical != 1 || c.RevisionOnly != 1 || c.ClockOnly != 1 || c.PhaseAndClock != 1 || c.Other != 1 || c.Fields["repositories[].cycle.cycle_id"] != 1 || c.Fields["repositories[].pending_files"] != 1 {
		t.Fatalf("bad counts: %+v", c)
	}
	raw, _ := json.Marshal(c)
	if strings.Contains(string(raw), "PRIVATE") {
		t.Fatal("value appeared in report")
	}
	dynamic := map[string]bool{}
	diffViewFields(reflect.ValueOf(map[string]int{}), reflect.ValueOf(map[string]int{"PRIVATE-PATH": 1}), "opaque", dynamic)
	if len(dynamic) != 1 || !dynamic["opaque"] {
		t.Fatal("map key disclosed")
	}
	m.observe([]byte("{"))
	emit()
	if m.counts.Invalid != 1 || m.counts.Baseline != 2 {
		t.Fatal("invalid sample must break continuity")
	}
}

// A bootstrap ACK can admit a newer view before the previous native dispatch
// returns. Never block the UI caller, reorder, or build an unbounded queue.
func TestDashboardDispatchRetainsOnlyLatestWhileWindowBusy(t *testing.T) {
	seen := make(chan int, 12)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	global := &cancelSnapshotEmitter{}
	e := &dashboardEmitter{global: global, dispatch: func(event *application.CustomEvent) {
		n := event.Data.(int)
		seen <- n
		if n == 1 {
			<-release
		}
	}}
	next := func(want int) {
		t.Helper()
		select {
		case got := <-seen:
			if got != want {
				t.Fatalf("received %d, want %d", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing dispatch %d", want)
		}
	}
	if e.Emit(snapshotEvent, 1) {
		t.Fatal("valid view cancelled")
	}
	next(1)
	for i := 2; i <= 10; i++ {
		e.Emit(snapshotEvent, i)
	}
	if !e.Emit(actionFeedbackEvent, "action") || global.calls != 1 {
		t.Fatal("ordinary cancellation not preserved")
	}
	if !e.Emit(snapshotEvent) {
		t.Fatal("invalid snapshot accepted")
	}
	close(release)
	next(10)
}

func (c deliveryLine) Write(b []byte) (int, error) { c <- string(b); return len(b), nil }

func TestDeliveryMeterCountsOnlyAdmittedViewsAndValidACKs(t *testing.T) {
	s := newGUIService(nil)
	if s.deliveryMeter != nil {
		t.Fatal("diagnostic must be off by default")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lines := make(deliveryLine, 2)
	s.startDeliveryMeter(ctx, lines, false)
	s.attachEmitter(&cancelSnapshotEmitter{})
	s.onChange(guiapp.ViewModel{Connected: true})
	s.attachEmitter(&countingSnapshotEmitter{})
	s.onChange(guiapp.ViewModel{Connected: true})
	first := s.Snapshot()
	s.onChange(guiapp.ViewModel{Connected: true, UptimeSec: 7})
	second := s.Snapshot()
	s.AcknowledgeSnapshot(first.Revision)
	s.AcknowledgeSnapshot(first.Revision) // duplicate
	s.AcknowledgeSnapshot(second.Revision)
	a, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case line := <-lines:
		want := fmt.Sprintf("sent=2 json_bytes=%d size_errors=0 cancelled=1 coalesced=1 ack=2 ignored_ack=1 pending=false", len(a)+len(b))
		if !strings.HasSuffix(strings.TrimSpace(line), want) {
			t.Fatalf("wrong counters: %s", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no final sample")
	}
	s.presentationMu.Lock()
	defer s.presentationMu.Unlock()
	if s.deliveryMeter != nil {
		t.Fatal("measurement still enabled")
	}
}

// Exercise the actual EventManager, not a mock which accidentally defines
// false as failure. Wails returns cancellation, not delivery success.
func TestStormSnapshotDeliveryWithRealWailsEventManager(t *testing.T) {
	host := application.New(application.Options{})
	if cancelled := host.Event.Emit("filees:test-snapshot-semantics"); cancelled {
		t.Fatal("ordinary Wails event unexpectedly cancelled")
	}
	s := newGUIService(nil)
	e := &realWailsSnapshotEmitter{manager: host.Event}
	s.attachEmitter(e)
	for i := 1; i <= 10000; i++ {
		s.onChange(guiapp.ViewModel{Connected: true, UptimeSec: int64(i)})
	}
	if e.calls != 1 {
		t.Fatalf("real Wails received %d unacknowledged snapshots, want 1", e.calls)
	}
	if latest := s.Snapshot(); latest.Revision != 10000 || latest.UptimeSec != 10000 {
		t.Fatalf("latest projection lost: revision=%d uptime=%d", latest.Revision, latest.UptimeSec)
	}
	s.AcknowledgeSnapshot(1)
	if e.calls != 2 || e.last.Revision != 10000 {
		t.Fatalf("ACK did not deliver latest view: calls=%d revision=%d", e.calls, e.last.Revision)
	}
	s.AcknowledgeSnapshot(1) // duplicate cannot release the latest view
	s.onChange(guiapp.ViewModel{Connected: true, UptimeSec: 10001})
	if e.calls != 2 {
		t.Fatal("duplicate ACK released a newer view")
	}
	s.AcknowledgeSnapshot(10000)
	if e.calls != 3 || e.last.Revision != 10001 {
		t.Fatal("next valid ACK did not resume delivery")
	}
}

type realWailsSnapshotEmitter struct {
	manager *application.EventManager
	calls   int
	last    Snapshot
}

func (e *realWailsSnapshotEmitter) Emit(name string, data ...any) bool {
	e.calls++
	e.last = data[0].(Snapshot)
	return e.manager.Emit(name, data...)
}

// A stopped/blank WebView never acknowledges. It must retain at most the
// current snapshot and one outstanding transport message, not every update.
func TestStormSnapshotDeliveryKeepsOneUnacknowledgedView(t *testing.T) {
	s := newGUIService(nil)
	e := &countingSnapshotEmitter{}
	s.attachEmitter(e)
	for i := 0; i < 10000; i++ {
		s.onChange(guiapp.ViewModel{Connected: true, UptimeSec: int64(i)})
	}
	if e.calls != 1 {
		t.Fatalf("blank renderer accumulated %d full snapshots, want 1", e.calls)
	}
	if latest := s.Snapshot(); latest.Revision != 10000 || latest.UptimeSec != 9999 {
		t.Fatalf("latest state lost: %+v", latest)
	}
}

func TestStormSnapshotDeliveryAcknowledgesOnlyPresentation(t *testing.T) {
	s := newGUIService(nil)
	e := &countingSnapshotEmitter{}
	s.attachEmitter(e)
	s.onChange(guiapp.ViewModel{Connected: true, UptimeSec: 1})
	for i := 2; i <= 100; i++ {
		s.onChange(guiapp.ViewModel{Connected: true, UptimeSec: int64(i)})
	}
	s.AcknowledgeSnapshot(0)   // older than the message actually sent
	s.AcknowledgeSnapshot(101) // not a view we own
	if e.calls != 1 {
		t.Fatal("invalid ACK released sender")
	}
	s.AcknowledgeSnapshot(1)
	if e.calls != 2 || e.last.Revision != 100 {
		t.Fatalf("did not send latest: %+v", e)
	}
	s.AcknowledgeSnapshot(1) // duplicate cannot release revision 100
	s.onChange(guiapp.ViewModel{Connected: true, UptimeSec: 101})
	if e.calls != 2 {
		t.Fatal("duplicate ACK released newer view")
	}
	s.AcknowledgeSnapshot(101) // freshly pulled initial Snapshot on a reopened page
	s.onChange(guiapp.ViewModel{Connected: true, UptimeSec: 102})
	if e.calls != 3 || e.last.Revision != 102 {
		t.Fatalf("reopened receiver stalled: %+v", e)
	}
}

func TestStormSnapshotDeliveryRetriesCancelledEmit(t *testing.T) {
	s := newGUIService(nil)
	e := &cancelSnapshotEmitter{}
	s.attachEmitter(e)
	s.onChange(guiapp.ViewModel{Connected: true})
	s.onChange(guiapp.ViewModel{Connected: true})
	if e.calls != 2 {
		t.Fatal("cancelled event retained the delivery slot")
	}
}

type cancelSnapshotEmitter struct{ calls int }

func (e *cancelSnapshotEmitter) Emit(string, ...any) bool { e.calls++; return true }

type countingSnapshotEmitter struct {
	calls int
	last  Snapshot
}

func (e *countingSnapshotEmitter) Emit(name string, data ...any) bool {
	if name == snapshotEvent {
		e.calls++
		e.last = data[0].(Snapshot)
	}
	return false // Wails: not cancelled; the browser still owes an ACK.
}
