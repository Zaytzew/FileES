// Package activity owns the daemon-side, durable recent synchronization feed.
package activity

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"filees/internal/durable"
)

const Schema = "filees.activity/v1"

// DefaultLimit bounds activity groups, not paths inside a commit.
const DefaultLimit = 20

type Kind string
type Stage string

const (
	Added    Kind = "added"
	Modified Kind = "modified"
	Deleted  Kind = "deleted"
	Renamed  Kind = "renamed"

	Detected   Stage = "detected"
	Pending    Stage = "pending"
	Publishing Stage = "publishing"
	Published  Stage = "published"
	Received   Stage = "received"
	Reconciled Stage = "reconciled"
	Failed     Stage = "failed"
)

type Entry struct {
	RepoID     string    `json:"repo_id"`
	Path       string    `json:"path"`
	Kind       Kind      `json:"kind"`
	Stage      Stage     `json:"stage"`
	DetectedAt time.Time `json:"detected_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	Revision   int64     `json:"revision,omitempty"`
	ErrorID    string    `json:"error_id,omitempty"`
	Size       *int64    `json:"size,omitempty"`
	// Presentation metadata only. Keep the persisted stage pending/detected so
	// an older daemon can still read the feed after a rollback.
	CloudReconciling bool `json:"cloud_reconciling,omitempty"`
}

// PresentationStage distinguishes cloud intake from an outgoing change without
// changing the durable queue, receipts, or IPC object's field set.
func (entry Entry) PresentationStage() string {
	if entry.CloudReconciling && (entry.Stage == Pending || entry.Stage == Detected) {
		return "cloud_reconciling"
	}
	return string(entry.Stage)
}

type document struct {
	Schema   string         `json:"schema"`
	Entries  []Entry        `json:"entries"`
	Sessions []SessionEvent `json:"sessions,omitempty"`
}

type Journal struct {
	mu       sync.Mutex
	path     string
	limit    int
	now      func() time.Time
	entries  map[string]Entry
	sessions []SessionEvent
}

func Open(path string, limit int) (*Journal, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("activity journal path must be absolute")
	}
	if limit <= 0 {
		limit = DefaultLimit
	}
	j := &Journal{path: filepath.Clean(path), limit: limit, now: time.Now, entries: make(map[string]Entry)}
	raw, err := os.ReadFile(j.path)
	if errors.Is(err, os.ErrNotExist) {
		return j, nil
	}
	if err != nil {
		return nil, err
	}
	var doc document
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Schema != Schema {
		return nil, errors.New("activity journal is invalid")
	}
	for _, entry := range doc.Entries {
		if err := validate(entry); err != nil {
			return nil, err
		}
		j.entries[key(entry.RepoID, entry.Path)] = entry
	}
	j.trim()
	// Session markers are supplemental; older readers ignore them. Keep their
	// retention independent from publications and never reinterpret them as paths.
	for _, event := range doc.Sessions {
		if validSessionEvent(event) {
			j.sessions = append(j.sessions, event)
		}
	}
	if len(j.sessions) > sessionLimit {
		j.sessions = j.sessions[len(j.sessions)-sessionLimit:]
	}
	return j, nil
}

// Record upserts one path. Successive pipeline stages replace the previous
// row, so the tray never presents the same object as both pending and done.
func (j *Journal) Record(entry Entry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.record(entry)
}

// RepairCompletedPublication closes an existing unfinished presentation row
// using a completed receipt. Missing/terminal/newer rows are never replayed:
// absence may mean retention, and the receipt is not a new user action.
// receiptWrittenAt is only a conservative presentation fence (local intent
// file metadata), not proof of the remote commit time. Keep both old times.
func (j *Journal) RepairCompletedPublication(receipt Entry, receiptWrittenAt time.Time) (bool, error) {
	if receipt.Stage != Published || receipt.Revision <= 0 || receipt.ErrorID != "" {
		return false, errors.New("completed activity repair requires a published receipt")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	k := key(receipt.RepoID, receipt.Path)
	old, exists := j.entries[k]
	if !exists || receiptWrittenAt.IsZero() || old.UpdatedAt.After(receiptWrittenAt) || old.Kind != receipt.Kind {
		return false, nil
	}
	switch old.Stage {
	case Detected, Pending, Publishing:
	default:
		return false, nil // Never replace received, published, reconciled or failed work.
	}
	updated := old
	updated.Stage, updated.Revision = Published, receipt.Revision
	updated.CloudReconciling = false
	if err := validate(updated); err != nil {
		return false, err
	}
	// Retention can discard groups when a pending row joins a published one.
	// On failure restore the whole projection so another attempt can persist it.
	before := make(map[string]Entry, len(j.entries))
	for key, entry := range j.entries {
		before[key] = entry
	}
	j.entries[k] = updated
	j.trim()
	if err := j.persist(); err != nil {
		j.entries = before
		return false, err
	}
	return true, nil
}

// RecordHydration records a completed virtual-file download, not an outgoing
// change or a proof that today's local file is clean. Check and write under the
// same journal lock: a concurrent pipeline entry must never be overwritten by
// a late hydration ACK. Reopening already received/published bytes is not a
// new revision and must not repeatedly notify after a daemon restart.
func (j *Journal) RecordHydration(entry Entry) (bool, error) {
	if entry.Stage != Received || entry.Revision <= 0 {
		return false, errors.New("hydration requires a received revision")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	probe := entry
	probe.UpdatedAt = j.now().UTC()
	if probe.DetectedAt.IsZero() {
		probe.DetectedAt = probe.UpdatedAt
	}
	if err := validate(probe); err != nil {
		return false, err
	}
	if old, ok := j.entries[key(entry.RepoID, entry.Path)]; ok {
		switch old.Stage {
		case Received, Published:
			if old.Revision >= entry.Revision {
				return false, nil
			}
		case Reconciled:
		default:
			return false, nil // Protect detected, queued, publishing and failed work.
		}
	}
	err := j.record(entry)
	return err == nil, err
}

// record requires j.mu to be held.
func (j *Journal) record(entry Entry) error {
	now := j.now().UTC()
	k := key(entry.RepoID, entry.Path)
	if old, ok := j.entries[k]; ok {
		if entry.DetectedAt.IsZero() {
			entry.DetectedAt = old.DetectedAt
		}
		if entry.Kind == "" {
			entry.Kind = old.Kind
		}
		if entry.Size == nil {
			entry.Size = old.Size
		}
		// Replaying an unchanged commit receipt is not a new publication.
		// Preserve its existing timestamp, including across daemon restarts.
		if entry.Stage == Published && old.Stage == Published && entry.Revision == old.Revision &&
			entry.Kind == old.Kind && entry.ErrorID == old.ErrorID && entry.DetectedAt.Equal(old.DetectedAt) &&
			(entry.Size == old.Size || (entry.Size != nil && old.Size != nil && *entry.Size == *old.Size)) {
			return nil
		}
	}
	if entry.DetectedAt.IsZero() {
		entry.DetectedAt = now
	}
	entry.UpdatedAt = now
	if err := validate(entry); err != nil {
		return err
	}
	j.entries[k] = entry
	j.trim()
	return j.persist()
}

func (j *Journal) List() []Entry {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.sorted()
}

// Forget removes the entry for repoID/path, if any. Used when a locally
// staged operation is cancelled before ever reaching the repository (e.g. a
// file added and deleted again before its first commit, or a delete for a
// path that was never actually under version control) -- there is nothing
// meaningful to report as Published or Failed for something that never
// really happened, and leaving the last-known stage in place would hang
// forever since nothing else will ever touch that path again.
func (j *Journal) Forget(repoID, path string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	k := key(repoID, path)
	if _, ok := j.entries[k]; !ok {
		return nil
	}
	delete(j.entries, k)
	return j.persist()
}

func (j *Journal) sorted() []Entry {
	out := make([]Entry, 0, len(j.entries))
	for _, entry := range j.entries {
		out = append(out, entry)
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].UpdatedAt.Equal(out[b].UpdatedAt) {
			return key(out[a].RepoID, out[a].Path) < key(out[b].RepoID, out[b].Path)
		}
		return out[a].UpdatedAt.After(out[b].UpdatedAt)
	})
	return out
}

func (j *Journal) trim() {
	ordered := j.sorted()
	kept := LimitGroups(ordered, j.limit)
	if len(kept) == len(ordered) {
		return
	}
	j.entries = make(map[string]Entry, len(kept))
	for _, entry := range kept {
		j.entries[key(entry.RepoID, entry.Path)] = entry
	}
}

// LimitGroups selects the first limit logical groups from newest-first entries,
// retaining every member even when paths from different groups are interleaved.
// It is shared by durable retention and IPC: neither may cut a commit in half.
// The result can contain more paths than limit. This is a latest-path activity
// feed, not immutable SVN history: a later stage for a path replaces its row.
//
// Received groups (what background updates brought in) have their own limit:
// sharing one with the owner's publications let a few of his own commits push
// every incoming change out of the journal (owner, 2026-09-28).
func LimitGroups(entries []Entry, limit int) []Entry {
	if limit <= 0 {
		limit = DefaultLimit
	}
	type groupKey struct {
		repo, stage, result string
	}
	selected := make(map[groupKey]bool)
	receivedGroups, otherGroups := 0, 0
	result := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		key := groupKey{repo: entry.RepoID, stage: entry.PresentationStage()}
		switch entry.Stage {
		case Published, Received:
			key.result = strconv.FormatInt(entry.Revision, 10)
		case Failed:
			key.result = entry.ErrorID
		}
		if !selected[key] {
			if entry.Stage == Received && receivedGroups < limit {
				selected[key] = true
				receivedGroups++
			} else if entry.Stage != Received && otherGroups < limit {
				selected[key] = true
				otherGroups++
			}
		}
		if selected[key] {
			result = append(result, entry)
		}
	}
	return result
}

func (j *Journal) persist() error {
	if err := os.MkdirAll(filepath.Dir(j.path), 0700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(document{Schema: Schema, Entries: j.sorted(), Sessions: j.sessions}, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(j.path), ".activity-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(append(raw, '\n'))
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, j.path); err != nil {
		return err
	}
	return durable.SyncDirectory(filepath.Dir(j.path))
}

func validate(entry Entry) error {
	if entry.CloudReconciling && (entry.Stage != Pending && entry.Stage != Detected) {
		return errors.New("cloud reconciliation requires an unfinished activity")
	}
	if strings.TrimSpace(entry.RepoID) == "" || entry.Path == "" || filepath.IsAbs(entry.Path) || filepath.Clean(entry.Path) == "." || strings.HasPrefix(filepath.Clean(entry.Path), ".."+string(filepath.Separator)) {
		return errors.New("activity repository and relative path are required")
	}
	switch entry.Kind {
	case Added, Modified, Deleted, Renamed:
	default:
		return errors.New("activity kind is invalid")
	}
	switch entry.Stage {
	case Detected, Pending, Publishing:
		if entry.Revision != 0 || entry.ErrorID != "" {
			return errors.New("unfinished activity cannot have a result")
		}
	case Published, Received:
		if entry.Revision <= 0 || entry.ErrorID != "" {
			return errors.New("published activity requires a revision")
		}
	case Reconciled:
		if entry.Revision != 0 || entry.ErrorID != "" {
			return errors.New("reconciled activity cannot claim a commit")
		}
	case Failed:
		if strings.TrimSpace(entry.ErrorID) == "" || entry.Revision != 0 {
			return errors.New("failed activity requires an error ID")
		}
	default:
		return errors.New("activity stage is invalid")
	}
	if entry.DetectedAt.IsZero() || entry.UpdatedAt.Before(entry.DetectedAt) {
		return errors.New("activity timestamps are invalid")
	}
	if entry.Size != nil && *entry.Size < 0 {
		return errors.New("activity size is invalid")
	}
	return nil
}

func key(repoID, path string) string { return repoID + "\x00" + filepath.ToSlash(filepath.Clean(path)) }
