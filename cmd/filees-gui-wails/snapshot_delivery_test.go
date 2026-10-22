package main

import (
	"testing"

	guiapp "filees/internal/gui/app"
	"github.com/wailsapp/wails/v3/pkg/application"
)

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
