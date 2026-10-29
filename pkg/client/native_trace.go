package client

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// NativeCommandTrace contains timing metadata only, never arguments or stderr.
// Its nonblocking channel must not change admission, cancellation or authority.
type NativeCommandTrace struct {
	At        time.Time `json:"at"`
	Token     string    `json:"token"`
	Command   uint64    `json:"command"`
	Operation string    `json:"operation"`
	Phase     string    `json:"phase"`
	Remote    bool      `json:"remote"`
	ElapsedNS int64     `json:"elapsed_ns"`
	Outcome   string    `json:"outcome"`
	Admission string    `json:"admission,omitempty"`
}

type nativeTraceKey struct{}
type nativeTraceLink struct {
	token, operation string
	command          uint64
	events           chan<- NativeCommandTrace
	dropped          *atomic.Uint64
}

var nativeTraceCommands atomic.Uint64

// WithNativeCommandTrace observes only work carrying this context. A full
// consumer queue increments dropped instead of delaying a native operation.
func WithNativeCommandTrace(ctx context.Context, token string, events chan<- NativeCommandTrace, dropped *atomic.Uint64) context.Context {
	if events == nil || len(token) == 0 || len(token) > 128 {
		return ctx
	}
	return context.WithValue(ctx, nativeTraceKey{}, nativeTraceLink{token: token, events: events, dropped: dropped})
}

func nativeTraceOperation(ctx context.Context, operation string) context.Context {
	link, ok := ctx.Value(nativeTraceKey{}).(nativeTraceLink)
	if !ok {
		return ctx
	}
	// Operation is a verb, never a URL/path from the argument vector.
	for _, c := range operation {
		if c < 'a' || c > 'z' {
			if c != '-' {
				operation = "other"
				break
			}
		}
	}
	if operation == "" || len(operation) > 32 {
		operation = "other"
	}
	link.operation, link.command = operation, nativeTraceCommands.Add(1)
	return context.WithValue(ctx, nativeTraceKey{}, link)
}

func nativeTraceSpan(ctx context.Context, phase string, remote bool) func(error) {
	link, ok := ctx.Value(nativeTraceKey{}).(nativeTraceLink)
	if !ok {
		return func(error) {}
	}
	start := time.Now()
	emit := func(outcome string, elapsed int64) {
		e := NativeCommandTrace{time.Now().UTC(), link.token, link.command, link.operation, phase, remote, elapsed, outcome,
			[3]string{"background", "metadata", "demand"}[nativeAdmissionClass(ctx)]}
		select {
		case link.events <- e:
		default:
			if link.dropped != nil {
				link.dropped.Add(1)
			}
		}
	}
	emit("begin", 0)
	return func(err error) {
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		if errors.Is(err, context.Canceled) {
			outcome = "canceled"
		}
		if errors.Is(err, context.DeadlineExceeded) {
			outcome = "deadline"
		}
		emit(outcome, time.Since(start).Nanoseconds())
	}
}
