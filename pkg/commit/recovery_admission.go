package commit

import (
	"errors"
	"sync"
)

// RecoveryAdmissionWait defers a local callback without waiting while its WC
// writer is held. The signal is only a scheduling hint, never authority to
// mutate a path or clear the durable recovery fence.
func RecoveryAdmissionWait(ready <-chan struct{}) error { return &recoveryAdmissionWait{ready} }

type recoveryAdmissionWait struct{ ready <-chan struct{} }

func (*recoveryAdmissionWait) Error() string                          { return "local recovery admission is waiting" }
func (*recoveryAdmissionWait) Unwrap() error                          { return ErrLocalStatusBusy }
func (e *recoveryAdmissionWait) RecoveryRetrySignal() <-chan struct{} { return e.ready }

type recoveryRetryState struct {
	mu      sync.Mutex
	signal  <-chan struct{}
	changed chan struct{}
}

func (r *recoveryRetryState) snapshot() (<-chan struct{}, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.changed == nil {
		r.changed = make(chan struct{})
	}
	return r.signal, r.changed
}

func (r *recoveryRetryState) record(err error) {
	var wait interface{ RecoveryRetrySignal() <-chan struct{} }
	var signal <-chan struct{}
	if errors.As(err, &wait) {
		signal = wait.RecoveryRetrySignal()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.signal != signal {
		r.signal = signal
		if r.changed != nil {
			close(r.changed)
		}
		r.changed = make(chan struct{})
	}
}

func (r *recoveryRetryState) consume(signal <-chan struct{}) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if signal == nil || r.signal != signal {
		return false
	}
	r.signal = nil
	return true
}
