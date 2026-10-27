package client

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestNativeTraceClientMutexIsNotMisreportedAsNetworkTime(t *testing.T) {
	c := raFake(t, `{"schema":"filees.native-svn/v1","ok":true}`)
	events := make(chan NativeCommandTrace, 20)
	var lost atomic.Uint64
	ctx, cancel := context.WithCancel(WithNativeCommandTrace(t.Context(), "opaque:mutex", events, &lost))
	defer cancel()
	c.mu.Lock()
	done := make(chan error, 1)
	go func() { _, err := c.nativeCommand(ctx, "", time.Second, "status"); done <- err }()
	select {
	case e := <-events:
		if e.Phase != "client_wait" || e.Outcome != "begin" {
			t.Fatal(e)
		}
	case <-time.After(time.Second):
		c.mu.Unlock()
		t.Fatal("no client lock observation")
	}
	time.Sleep(25 * time.Millisecond)
	cancel()
	c.mu.Unlock()
	if err := <-done; err == nil {
		t.Fatal("canceled client ran")
	}
	var waited bool
	for len(events) > 0 {
		e := <-events
		if e.Phase == "process" {
			t.Fatal("launched canceled work")
		}
		waited = waited || (e.Phase == "client_wait" && e.ElapsedNS >= int64(20*time.Millisecond))
	}
	if !waited {
		t.Fatal("client wait missing")
	}
}
