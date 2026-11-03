package client

import (
	"context"
	"errors"
	"sync"
)

// ErrNativeAdmissionDeferred means no helper was started before the caller's
// deadline. It is not a failed SVN operation; the deadline remains discoverable.
var ErrNativeAdmissionDeferred = errors.New("native process admission deferred")

// Process-wide, not per WC. Remote work leaves two slots for local inspection.
// Slots cover the whole child lifetime (including pipe drain), not just Start.
// Admission does not consume the child's execution timeout; the caller's
// deadline still bounds the wait. This never retries an operation.
type nativeProcessBudget struct {
	mu             sync.Mutex
	all, remote    chan struct{}
	waiting        [3][]*nativeWaiter
	interactiveRun int
	metadataRun    int
	demandActive   int
}

type nativeWaiter struct {
	ctx     context.Context
	remote  bool
	ready   chan struct{}
	granted bool
	class   int
}

const nativeInteractiveBurst = 3
const nativeDemandClass = 2

func newNativeProcessBudget() *nativeProcessBudget {
	return &nativeProcessBudget{all: make(chan struct{}, 4), remote: make(chan struct{}, 2)}
}

var nativeProcesses = newNativeProcessBudget()

type nativeRemoteContextKey struct{}
type nativeInteractiveReadKey struct{}
type nativeDemandReadKey struct{}

// WithInteractiveRead marks a short user-requested metadata read. Do not use
// for background refresh, content transfers or mutations. It changes admission
// only, not authorization, process limits, retries or already running work.
func WithInteractiveRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeInteractiveReadKey{}, true)
}

// WithDemandRead marks application-demand content, not batch hydration or
// indexing. It does not attest a human gesture or grant access. Only one such
// operation runs at once; short metadata reads and background work retain
// bounded admission opportunities. Already running children are not preempted.
func WithDemandRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeDemandReadKey{}, true)
}

func nativeAdmissionClass(ctx context.Context) int {
	if demand, _ := ctx.Value(nativeDemandReadKey{}).(bool); demand {
		return nativeDemandClass
	}
	if interactive, _ := ctx.Value(nativeInteractiveReadKey{}).(bool); interactive {
		return 1
	}
	return 0
}

func (b *nativeProcessBudget) acquire(ctx context.Context, remote bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	class := nativeAdmissionClass(ctx)
	w := &nativeWaiter{ctx: ctx, remote: remote, ready: make(chan struct{}), class: class}
	b.mu.Lock()
	b.waiting[class] = append(b.waiting[class], w)
	b.dispatch()
	b.mu.Unlock()
	select {
	case <-w.ready:
	case <-ctx.Done():
	}
	b.mu.Lock()
	if err := ctx.Err(); err != nil {
		if w.granted {
			b.put(w)
		} else {
			for i, item := range b.waiting[class] {
				if item == w {
					b.remove(class, i)
					break
				}
			}
		}
		b.dispatch()
		b.mu.Unlock()
		return nil, err
	}
	b.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { b.mu.Lock(); defer b.mu.Unlock(); b.put(w); b.dispatch() }) }, nil
}

// Below: mu must be held. Reserve both permits together, never a partial
// reservation. Skip ineligible remote waiters so local inspection can run.
func (b *nativeProcessBudget) eligible(class int) int {
	if class == nativeDemandClass && b.demandActive > 0 {
		return -1
	}
	for i := 0; i < len(b.waiting[class]); {
		w := b.waiting[class][i]
		if w.ctx.Err() != nil {
			b.remove(class, i)
			continue
		}
		if !w.remote || len(b.remote) < cap(b.remote) {
			return i
		}
		i++
	}
	return -1
}

func (b *nativeProcessBudget) remove(class, index int) *nativeWaiter {
	q := b.waiting[class]
	w := q[index]
	copy(q[index:], q[index+1:])
	q[len(q)-1] = nil
	b.waiting[class] = q[:len(q)-1]
	return w
}

func (b *nativeProcessBudget) dispatch() {
	for len(b.all) < cap(b.all) {
		background, interactive, demand := b.eligible(0), b.eligible(1), b.eligible(nativeDemandClass)
		class, index := 0, background
		if background < 0 || b.interactiveRun < nativeInteractiveBurst {
			if interactive >= 0 && (demand < 0 || b.metadataRun < nativeInteractiveBurst) {
				class, index = 1, interactive
			} else if demand >= 0 {
				class, index = nativeDemandClass, demand
			}
		}
		if index < 0 {
			return
		}
		w := b.remove(class, index)
		b.all <- struct{}{}
		if w.remote {
			b.remote <- struct{}{}
		}
		w.granted = true
		if class == nativeDemandClass {
			b.demandActive++
			b.metadataRun = 0
		} else if class == 1 && b.metadataRun < nativeInteractiveBurst {
			b.metadataRun++
		}
		if class != 0 {
			if b.interactiveRun < nativeInteractiveBurst {
				b.interactiveRun++
			}
		} else {
			b.interactiveRun = 0
		}
		close(w.ready)
	}
}

func (b *nativeProcessBudget) put(w *nativeWaiter) {
	<-b.all
	if w.class == nativeDemandClass {
		b.demandActive--
	}
	if w.remote {
		<-b.remote
	}
	w.granted = false
}
