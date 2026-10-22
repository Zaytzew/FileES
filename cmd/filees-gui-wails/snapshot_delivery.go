package main

// emitSnapshot gives the browser at most one unacknowledged complete view.
// Wails' asynchronous event mailbox is unbounded; a timer alone cannot bound
// it when a renderer is slower than the producer or has disappeared. Pending
// updates replace service.snapshot, never accumulate as transport messages.
func (service *GUIService) emitSnapshot() {
	service.presentationMu.Lock()
	defer service.presentationMu.Unlock()
	if service.presentationPending {
		return
	}
	service.mu.RLock()
	emitter, next := service.emitter, service.snapshot
	service.mu.RUnlock()
	if emitter == nil {
		return
	}
	service.presentationPending = true
	service.presentationRevision = next.Revision
	// Wails returns true when a hook CANCELLED the event, not when the
	// renderer received it. An ordinary false must retain the slot until ACK.
	if cancelled := emitter.Emit(snapshotEvent, next); cancelled {
		service.presentationPending = false
	}
}

// AcknowledgeSnapshot is presentation-only: the main browser calls it AFTER
// rendering a view. It cannot acknowledge any daemon mutation, publication,
// action fence or journal record. Internal Snapshot readers do not ACK.
// A reopened browser can ACK its freshly pulled latest view to resume delivery.
func (service *GUIService) AcknowledgeSnapshot(revision uint64) {
	service.presentationMu.Lock()
	service.mu.RLock()
	latest := service.snapshot.Revision
	service.mu.RUnlock()
	if !service.presentationPending || revision < service.presentationRevision || revision > latest {
		service.presentationMu.Unlock()
		return
	}
	service.presentationPending = false
	service.presentationMu.Unlock()
	if revision < latest {
		service.emitSnapshot()
	}
}
