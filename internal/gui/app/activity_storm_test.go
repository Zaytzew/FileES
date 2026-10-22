package app

import (
	"context"
	contract "filees/pkg/contract/v1"
	"sync/atomic"
	"testing"
	"time"
)

func TestStormActivityRefreshIsBoundedAndSequenceGapsStillFenceImmediately(t *testing.T) {
	events := make(chan contract.Event)
	var calls atomic.Int64
	daemon := &fakeDaemon{
		subscribe: func(context.Context) (<-chan contract.Event, error) { return events, nil },
		systemStatus: func(context.Context) (*contract.SystemStatusResult, error) {
			return &contract.SystemStatusResult{UptimeSec: calls.Add(1)}, nil
		},
	}
	views := newVMCollector()
	clock := newFakeClock()
	app := startApp(t.Context(), daemon, views, clock, &fakeBackoff{steps: []time.Duration{time.Hour}})
	views.waitFor(t, time.Second, func(vm ViewModel) bool { return vm.Connected && !vm.Stale })
	events <- contract.Event{Sequence: 1, Type: contract.EvActivityChanged}
	views.waitFor(t, time.Second, func(vm ViewModel) bool { return vm.UptimeSec == 2 })
	for sequence := int64(2); sequence <= 10001; sequence++ {
		events <- contract.Event{Sequence: sequence, Type: contract.EvActivityChanged}
	}
	app.msgCh <- msgActionStart{action: PendingAction{ID: "barrier"}}
	views.waitFor(t, time.Second, func(vm ViewModel) bool { return len(vm.PendingActions) > 0 })
	if n := calls.Load(); n != 2 {
		t.Fatalf("burst caused %d full refreshes, want startup + leading", n)
	}
	clock.Advance(time.Second)
	views.waitFor(t, time.Second, func(vm ViewModel) bool { return vm.UptimeSec == 3 })
	// A gap must not wait for this presentation throttle.
	events <- contract.Event{Sequence: 10003, Type: contract.EvActivityChanged}
	views.waitFor(t, time.Second, func(vm ViewModel) bool { return vm.Stale })
	views.waitFor(t, time.Second, func(vm ViewModel) bool { return vm.UptimeSec == 4 && !vm.Stale })
	close(events)
	views.waitFor(t, time.Second, func(vm ViewModel) bool { return !vm.Connected })
	clock.Advance(time.Second)
	if n := calls.Load(); n != 4 {
		t.Fatalf("stale timer refreshed disconnected session: %d", n)
	}
}
