//go:build !nocfapi

package main

import (
	"context"
	"time"

	contract "filees/pkg/contract/v1"
	"filees/pkg/localrepo"
)

// A missing/incompatible helper must not disappear into a startup warning.
// No provider or mutation service is installed on this path.
func (m *anchorManager) unavailableRuntime(detail string) func(context.Context) {
	if m.lifecycle == nil {
		return nil
	}
	return func(ctx context.Context) {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			for _, record := range m.lifecycle.List() {
				if record.Anchor && record.State == localrepo.StateAttached {
					m.setRuntime(record, "failed", detail)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}
}

func (m *anchorManager) clearRuntime(record localrepo.Record) {
	m.runtimeMu.Lock()
	delete(m.runtimeStatus, anchorKey(record))
	delete(m.treeStatus, anchorKey(record))
	delete(m.treeWait, anchorKey(record))
	m.runtimeMu.Unlock()
	if m.guardChanged != nil {
		m.guardChanged(record.RepoID)
	}
}

// The source is read without the manager's lifecycle mutex: reconcile can
// publish it to a newly registered RepoState while holding that mutex.
func (m *anchorManager) runtimeOf(key string) *contract.AnchorRuntimeStatus {
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	value, ok := m.runtimeStatus[key]
	if tree, exists := m.treeStatus[key]; exists && value.Phase != "failed" && (tree.Phase == "failed" || value.Phase == "ready") {
		return &tree
	}
	if !ok {
		return nil
	}
	if value.Phase == "ready" && value.Detail == "" {
		value.Detail = m.treeWait[key]
	}
	return &value
}

// Read on demand through the existing runtime source. A deferred check is
// neither a provider failure nor a reason to wake the GUI on every retry.
func (m *anchorManager) noteTreeWait(record localrepo.Record, detail string) {
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	if detail == "" {
		delete(m.treeWait, anchorKey(record))
		return
	}
	if m.treeWait == nil {
		m.treeWait = make(map[string]string)
	}
	m.treeWait[anchorKey(record)] = detail
}

// Waiting is not readiness. Do not erase an earlier failure until an entire
// tree pass has persisted its receipt, or hide a disconnected provider.
func (m *anchorManager) setTreeRuntimePending(record localrepo.Record, detail string) {
	key := anchorKey(record)
	m.runtimeMu.Lock()
	if m.treeStatus[key].Phase == "failed" {
		m.runtimeMu.Unlock()
		return
	}
	previous := m.treeStatus[key]
	if m.treeStatus == nil {
		m.treeStatus = make(map[string]contract.AnchorRuntimeStatus)
	}
	since := previous.Since
	if previous.Phase != "refreshing" {
		since = time.Now().UTC().Format(time.RFC3339Nano)
	}
	m.treeStatus[key] = contract.AnchorRuntimeStatus{Phase: "refreshing", Detail: detail, Since: since}
	m.runtimeMu.Unlock()
	m.publishRuntime(record)
	if previous.Phase != "refreshing" && m.guardChanged != nil {
		m.guardChanged(record.RepoID)
	}
}

// A connected provider is not evidence that remote placeholders are current.
// Only a complete, persisted tree pass clears this independent failure.
func (m *anchorManager) setTreeRuntimeError(record localrepo.Record, err error) {
	key := anchorKey(record)
	m.runtimeMu.Lock()
	changed := false
	if err == nil {
		_, changed = m.treeStatus[key]
		delete(m.treeStatus, key)
	} else {
		detail := "Remote folder refresh: " + err.Error()
		if len(detail) > 2048 {
			detail = detail[:2048]
		}
		if m.treeStatus[key].Detail != detail {
			if m.treeStatus == nil {
				m.treeStatus = make(map[string]contract.AnchorRuntimeStatus)
			}
			m.treeStatus[key] = contract.AnchorRuntimeStatus{Phase: "failed", Detail: detail, Since: time.Now().UTC().Format(time.RFC3339Nano)}
			changed = true
		}
	}
	m.runtimeMu.Unlock()
	m.publishRuntime(record)
	if changed && m.guardChanged != nil {
		m.guardChanged(record.RepoID)
	}
}

func (m *anchorManager) publishRuntime(record localrepo.Record) {
	if m.repos == nil {
		return
	}
	if repo := m.repos(record.ServerID, record.RepoID); repo != nil {
		key := anchorKey(record)
		repo.SetAnchorRuntimeSource(func() *contract.AnchorRuntimeStatus {
			state := m.runtimeOf(key)
			if state != nil && state.Phase != "failed" {
				if slot, waiting := shortAnchorProbes.waiting(record.LocalPath); waiting {
					return &contract.AnchorRuntimeStatus{Phase: "connecting", Detail: errAnchorProbeWaiting.Error() + ": " + slot.verb, Since: slot.start.UTC().Format(time.RFC3339Nano)}
				}
			}
			return state
		})
	}
}

func (m *anchorManager) setRuntime(record localrepo.Record, phase, detail string) {
	if len(detail) > 2048 {
		detail = detail[:2048]
	}
	key := anchorKey(record)
	m.runtimeMu.Lock()
	previous := m.runtimeStatus[key]
	// Background retry is not evidence of recovery. Keep the failure and its
	// original timestamp until the helper actually announces connected.
	if previous.Phase == "failed" && (phase == "preparing" || phase == "connecting") {
		m.runtimeMu.Unlock()
		m.publishRuntime(record)
		return
	}
	if previous.Phase == phase && previous.Detail == detail {
		m.runtimeMu.Unlock()
		m.publishRuntime(record)
		return
	}
	if m.runtimeStatus == nil {
		m.runtimeStatus = make(map[string]contract.AnchorRuntimeStatus)
	}
	m.runtimeStatus[key] = contract.AnchorRuntimeStatus{Phase: phase, Detail: detail, Since: time.Now().UTC().Format(time.RFC3339Nano)}
	m.runtimeMu.Unlock()
	m.publishRuntime(record)
	if m.guardChanged != nil {
		m.guardChanged(record.RepoID)
	}
}
