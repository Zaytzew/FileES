package client

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestNativeTraceSeparatesAdmissionFromProcessAndDoesNotLaunchCanceledWork(t *testing.T) {
	c := raFake(t, `{"schema":"filees.native-svn/v1","ok":true}`)
	events := make(chan NativeCommandTrace, 32)
	var lost atomic.Uint64
	ctx := WithNativeCommandTrace(t.Context(), "opaque:1", events, &lost)
	var releases []func()
	for range 4 {
		release, err := nativeProcesses.acquire(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 35*time.Millisecond)
	_, err := c.nativeCommand(waitCtx, "", time.Second, "status")
	cancel()
	for _, release := range releases {
		release()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	var waited bool
	for len(events) > 0 {
		e := <-events
		if e.Phase == "process" {
			t.Fatal("launched while budget held")
		}
		if e.Phase == "budget_wait" && e.Outcome == "deadline" {
			waited = e.ElapsedNS >= int64(25*time.Millisecond)
		}
	}
	if !waited {
		t.Fatal("missing bounded queue wait")
	}
	if _, err := c.nativeCommand(ctx, "", 10*time.Second, "--version"); err != nil {
		t.Fatal(err)
	}
	var began, ended bool
	for len(events) > 0 {
		e := <-events
		if e.Token != "opaque:1" || e.Command == 0 {
			t.Fatalf("lost correlation: %+v", e)
		}
		if e.Phase == "process" {
			began = began || e.Outcome == "begin"
			ended = ended || e.Outcome == "ok"
		}
	}
	if !began || !ended || lost.Load() != 0 {
		t.Fatal("incomplete process timing", began, ended, lost.Load())
	}
}

func TestNativeTraceFullConsumerCannotHoldAdmission(t *testing.T) {
	events := make(chan NativeCommandTrace, 1)
	var lost atomic.Uint64
	ctx := nativeTraceOperation(WithNativeCommandTrace(t.Context(), "opaque", events, &lost), "secret/path")
	start := time.Now()
	for range 10000 {
		done := nativeTraceSpan(ctx, "budget_wait", true)
		done(context.Canceled)
	}
	if time.Since(start) > time.Second || lost.Load() != 19999 {
		t.Fatal("trace applied backpressure", lost.Load())
	}
	if e := <-events; e.Operation != "other" {
		t.Fatalf("leaked arguments: %+v", e)
	}
}
