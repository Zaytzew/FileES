package watcher

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"filees/internal/durable"
	contract "filees/pkg/contract/v1"
)

const stormThreshold = 256
const stormQuiet = 30 * time.Second

// One constant-size coordinator per scanner. Its marker survives restart;
// neither elapsed wall time nor an empty event channel can release it.
type changeStorm struct {
	mu                           sync.Mutex
	path                         string
	now                          func() time.Time
	held, scanning               bool
	since, quietSince            time.Time
	changes, quietScans, pending int
	persistErr                   error
}

func newChangeStorm(path string) (*changeStorm, error) {
	s := &changeStorm{path: path, now: time.Now}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("change storm marker is not a regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var marker struct {
		Version int `json:"version"`
	}
	if json.Unmarshal(raw, &marker) != nil || marker.Version != 1 {
		return nil, errors.New("invalid change storm marker; preserve state for diagnosis")
	}
	s.held, s.since = true, s.now()
	return s, nil
}

func (s *changeStorm) holdLocked() {
	write := !s.held || s.persistErr != nil
	if !s.held {
		s.held, s.since = true, s.now()
		s.changes = 0
	}
	s.quietSince, s.quietScans = time.Time{}, 0
	if !write {
		return
	}
	s.persistErr = atomicWriteJSONInExistingDir(s.path, struct {
		Version int `json:"version"`
	}{1})
	if s.persistErr == nil {
		s.persistErr = durable.SyncDirectory(filepath.Dir(s.path))
	}
}

func (s *changeStorm) start() { s.mu.Lock(); s.scanning = true; s.mu.Unlock() }

func (s *changeStorm) collected(changes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending += changes
	if changes >= stormThreshold {
		s.holdLocked()
	}
	if changes > 0 {
		s.changes += changes
		s.quietSince, s.quietScans = time.Time{}, 0
	}
}

func (s *changeStorm) restored(entries int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entries >= stormThreshold && !s.held {
		s.holdLocked()
	}
}

func (s *changeStorm) accepted(count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending -= count
	if s.pending < 0 {
		s.pending = 0
	}
	// Acceptance is not a full tree observation and must never resume sync.
}

func (s *changeStorm) checkpointAllowed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.held || (s.pending == 0 && s.persistErr == nil)
}

func (s *changeStorm) complete(valid bool, changes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scanning = false
	if !s.held {
		return
	}
	if s.persistErr != nil {
		s.holdLocked()
		return
	}
	if !valid || changes != 0 || s.pending != 0 {
		s.quietSince, s.quietScans = time.Time{}, 0
		return
	}
	now := s.now()
	if s.quietSince.IsZero() {
		s.quietSince = now
	}
	s.quietScans++
	if s.quietScans < 2 || now.Before(s.quietSince.Add(stormQuiet)) {
		return
	}
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.persistErr = err
		return
	}
	if err := durable.SyncDirectory(filepath.Dir(s.path)); err != nil {
		s.persistErr = err
		return
	}
	s.held = false
	s.changes, s.quietScans = 0, 0
}

func (s *changeStorm) status() *contract.ChangeStormStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.held {
		return nil
	}
	phase := "collecting"
	if !s.quietSince.IsZero() && !s.scanning && s.pending == 0 {
		phase = "settling"
	}
	status := &contract.ChangeStormStatus{Phase: phase, Since: s.since.UTC().Format(time.RFC3339Nano), Changes: s.changes, QuietScans: s.quietScans, PendingEvents: s.pending}
	if s.persistErr != nil {
		status.Detail = s.persistErr.Error()
	}
	return status
}

func (s *Scanner) ChangeStormStatus() *contract.ChangeStormStatus { return s.storm.status() }
func (s *Scanner) ChangeStormPaused() bool                        { return s.storm.status() != nil }
func (s *Scanner) RestoreStormBacklog(entries int) {
	before := s.stormPhase()
	s.storm.restored(entries)
	s.notifyStormTransition(before)
}
func (s *Scanner) AcceptStormEvents(count int) { s.storm.accepted(count) }

func (s *Scanner) stormPhase() string {
	if status := s.ChangeStormStatus(); status != nil {
		return status.Phase
	}
	return ""
}
func (s *Scanner) notifyStormTransition(before string) {
	if s.stormChanged != nil && before != s.stormPhase() {
		s.stormChanged()
	}
}

// Invoked while walking, before hashing/collecting the complete event batch.
// A very large scan must not leave publication open until its walk finishes.
func (s *Scanner) observeScanChange() {
	s.scanActivity++
	if s.scanActivity == stormThreshold {
		before := s.stormPhase()
		s.storm.mu.Lock()
		s.storm.holdLocked()
		s.storm.mu.Unlock()
		s.notifyStormTransition(before)
	}
}
