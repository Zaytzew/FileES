// Package localrepo persists daemon-owned repository creation requests and
// local attachment intents. Server authority is deliberately not stored here.
package localrepo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"filees/internal/durable"
	"filees/pkg/clientview"
	"filees/pkg/errcat"

	"github.com/google/uuid"
)

const Schema = "filees.local-repository-lifecycle/v1"

type State string

const (
	StateRequestPending State = "request_pending"
	// StateRepositoryCreated is the durable boundary after the server has
	// created the repository but before the initial snapshot is acknowledged.
	// Unlike StateError it continues to own its local path and repository ID:
	// retries must resume this operation, never mint another server repository.
	StateRepositoryCreated State = "repository_created"
	StateUnattached        State = "unattached"
	StatePolicyPending     State = "policy_pending"
	StateAttaching         State = "attaching"
	StateAttached          State = "attached"
	StateRelocating        State = "relocating"
	// StateReconciling is entered after LOAD_REPOSITORY_DUMP succeeds
	// server-side: the repository's UUID and entire history changed, so the
	// existing WC at LocalPath must be discarded and rechecked out in
	// place, never merged via a normal svn update
	// (LOAD_REPOSITORY_DUMP_CONCEPT.md §7). Unlike StateRelocating there is
	// no PendingLocalPath: the target path is the same as LocalPath.
	StateReconciling State = "reconciling"
	StateDetaching   State = "detaching"
	StateDeleting    State = "deleting"
	StateDetached    State = "detached"
	StateDeleted     State = "deleted"
	StateError       State = "error"
	// StateAbandoned is a local tombstone for a user-ended create/attach
	// attempt. It releases the path and repo ID without changing server state
	// or deleting any user data.
	StateAbandoned State = "abandoned"
)

type Record struct {
	ShelfFetch  ShelfFetch `json:"shelf_fetch,omitempty"`
	OperationID string     `json:"operation_id"`
	ServerID    string     `json:"server_id"`
	RepoID      string     `json:"repo_id,omitempty"`
	RepoURL     string     `json:"repo_url,omitempty"`
	Access      string     `json:"access,omitempty"`
	// Purpose survives restart so an upload shelf can never be promoted into
	// the ordinary synchronizing/committing repository pipeline.
	Purpose string `json:"purpose,omitempty"`
	// Sparse survives restart for the same reason as Purpose: a working copy
	// started from the unattached browser holds only chosen paths, and no
	// resume may turn it into a full checkout behind the user's back.
	// SparsePath is the first chosen path, brought in before the daemon starts
	// supervising the copy; later ones go through the running commit service.
	Sparse     bool   `json:"sparse,omitempty"`
	SparsePath string `json:"sparse_path,omitempty"`
	// Anchor marks a sparse copy whose folder is also an Explorer anchor
	// (native/filees-cfapi): it starts empty, is seeded with placeholders and
	// takes paths in as they are opened. The daemon keeps the anchor connected
	// for as long as the copy is attached, across restarts.
	Anchor           bool   `json:"anchor,omitempty"`
	ExplorerShortcut bool   `json:"explorer_shortcut,omitempty"` // local WC preference, default off
	DisplayName      string `json:"display_name,omitempty"`
	LocalPath        string `json:"local_path"`
	PendingLocalPath string `json:"pending_local_path,omitempty"`
	// Queued relocation reserves a target while the attached writer finishes.
	// It enters StateRelocating only under the execution fence; kept through
	// execution so shutdown can resume the same intent.
	RelocationQueued bool `json:"relocation_queued,omitempty"`
	// Conversion reuses the queued relocation's path reservation and execution
	// fence, but must NEVER run through the ordinary relocation/detach cleanup.
	ConversionID string `json:"conversion_id,omitempty"`
	// RelocationAdoptExisting distinguishes a user-selected moved WC from a
	// normal relocation. The provisioner must validate and adopt this path;
	// it must never checkout into or otherwise replace it.
	RelocationAdoptExisting    bool `json:"relocation_adopt_existing,omitempty"`
	RelocationMoveExisting     bool `json:"relocation_move_existing,omitempty"`
	RelocationPreserveRecovery bool `json:"relocation_preserve_recovery,omitempty"`
	// Private snapshot authority for rebinding an unfinished publication only
	// after verified relocation. Survives CompleteRelocation until startup ACK.
	PublicationRelocationSource string `json:"publication_relocation_source,omitempty"`
	PublicationRelocationProof  string `json:"publication_relocation_proof,omitempty"`
	// Kept through CompleteRelocation until the retained source has been
	// verified and retired. It is a private journal, never a WC pathname.
	RelocationCopyJournal string `json:"relocation_copy_journal,omitempty"`
	DetachOperationID     string `json:"detach_operation_id,omitempty"`
	DeleteRepository      bool   `json:"delete_repository,omitempty"`
	// DeleteLocal: after the metadata is removed, the folder itself goes to
	// the recycle bin (owner, 2026-09-28: "Usuń również lokalny folder").
	// Persisted so a restart finishes what the user chose.
	DeleteLocal bool `json:"delete_local,omitempty"`
	// ServerDeleteCompleted is the durable semantic boundary between the
	// remote deletion and best-effort removal of local working-copy metadata.
	// Once set, retries must never issue DELETE_REPOSITORY again.
	ServerDeleteCompleted bool   `json:"server_delete_completed,omitempty"`
	RetainUntil           string `json:"retain_until,omitempty"`
	RecoveryPrepared      bool   `json:"recovery_prepared,omitempty"`
	RecoveryKitPath       string `json:"recovery_kit_path,omitempty"`
	// RecoveryDismissed is a client-local acknowledgement of a retained
	// server archive. It removes the capability from local projections without
	// changing the server's retention deadline or deleting server data.
	RecoveryDismissed     bool `json:"recovery_dismissed,omitempty"`
	LocalCleanupCompleted bool `json:"local_cleanup_completed,omitempty"`
	// RemoteDeletionObserved is a terminal receipt from the authenticated
	// state emitter. StateDetached preserves user files; metadata cleanup has
	// separate durable receipts and does not claim server archive recovery.
	RemoteDeletionObserved   bool   `json:"remote_deletion_observed,omitempty"`
	RemoteCleanupStarted     bool   `json:"remote_cleanup_started,omitempty"`
	LocalProjectionDismissed bool   `json:"local_projection_dismissed,omitempty"`
	PreservedCopyStatus      string `json:"preserved_copy_status,omitempty"`
	// Keep the second path of an interrupted relocation as evidence, not as
	// an instruction to resume it or to remove either folder.
	PreservedAlternatePath string `json:"preserved_alternate_path,omitempty"`
	// ReconcileOperationID is minted fresh by BeginReconcile and reused
	// across daemon restarts so the orchestration's own staging (named
	// after this ID, mirroring CreateFSFS's operationID convention) is
	// resumable instead of colliding with an abandoned prior attempt.
	ReconcileOperationID string `json:"reconcile_operation_id,omitempty"`
	// LoadDumpApplyIgnorePolicy/LoadDumpKeepLastRevisions are the user's
	// LOAD_REPOSITORY_DUMP options, persisted here (not just passed through
	// an in-memory enqueue) so a daemon restart mid-reconcile resumes with
	// the same options rather than losing them.
	LoadDumpApplyIgnorePolicy bool      `json:"load_dump_apply_ignore_policy,omitempty"`
	LoadDumpKeepLastRevisions *int      `json:"load_dump_keep_last_revisions,omitempty"`
	State                     State     `json:"state"`
	LastError                 string    `json:"last_error,omitempty"`
	LastErrorKey              string    `json:"last_error_key,omitempty"`
	CreatedAt                 time.Time `json:"created_at"`
	UpdatedAt                 time.Time `json:"updated_at"`
}

type document struct {
	Schema  string   `json:"schema"`
	Records []Record `json:"records"`
}

type Store struct {
	anchorsRetired bool // runtime fence after applying a build without anchor support
	mu             sync.Mutex
	path           string
	records        map[string]Record
	now            func() time.Time
}

func Open(path string) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("local repository lifecycle path must be absolute")
	}
	s := &Store{path: filepath.Clean(path), records: make(map[string]Record), now: time.Now}
	f, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 1<<20))
	dec.DisallowUnknownFields()
	var doc document
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode local repository lifecycle: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("local repository lifecycle contains trailing data")
	}
	if doc.Schema != Schema {
		return nil, errors.New("local repository lifecycle schema is invalid")
	}
	for _, record := range doc.Records {
		// Historical StateDeleted records predate the three explicit receipts.
		// They could only be reached after both remote deletion and local
		// metadata removal, but no recoverable archive was issued. Migrate them
		// in memory as an already-expired capability; current in-progress
		// deletions still have to prove every boundary independently.
		if record.State == StateDeleted {
			if !record.ServerDeleteCompleted {
				record.ServerDeleteCompleted = true
				record.RetainUntil = record.UpdatedAt.UTC().Format(time.RFC3339Nano)
				record.RecoveryPrepared = true
				record.RecoveryKitPath = ""
			}
			record.LocalCleanupCompleted = true
		}
		if err := validate(record); err != nil {
			return nil, err
		}
		if _, exists := s.records[record.OperationID]; exists {
			return nil, errors.New("duplicate local repository operation")
		}
		s.records[record.OperationID] = record
	}
	return s, nil
}

func (s *Store) BeginCreate(serverID, displayName, localPath string) (Record, error) {
	return s.BeginCreateOperation(uuid.NewString(), serverID, displayName, localPath)
}

func (s *Store) BeginCreateOperation(operationID, serverID, displayName, localPath string) (Record, error) {
	return s.begin(Record{OperationID: operationID, ServerID: serverID, DisplayName: strings.TrimSpace(displayName), LocalPath: localPath, State: StateRequestPending})
}

func (s *Store) BeginAttach(serverID, repoID, localPath string, required bool) (Record, error) {
	state := StateUnattached
	if required {
		state = StatePolicyPending
	}
	// The folder's own name is kept from the start, which is the only moment it
	// is certainly available.
	//
	// BeginCreate has always recorded one; BeginAttach - the path taken when a
	// folder already on disk is adopted - recorded nothing, so the record knew
	// the repository only by UUID. That is invisible while the server's view
	// carries the name, and it is the case that reached the owner: after the
	// repository was deleted the view stopped carrying it, and his interface
	// showed a bare UID exactly where he had to decide whether to download the
	// archive. A record whose whole purpose is to outlive the server's
	// knowledge should not depend on the server for what to call itself.
	return s.begin(Record{
		ServerID: serverID, RepoID: repoID, LocalPath: localPath,
		DisplayName: folderName(localPath), State: state,
	})
}

// BeginSparseAttach is BeginAttach for the unattached browser: the working
// copy starts empty and holds sparsePath (a slash-separated path inside the
// repository) and whatever the user chooses later.
func (s *Store) BeginSparseAttach(serverID, repoID, localPath, sparsePath string, required bool) (Record, error) {
	sparsePath = strings.Trim(strings.TrimSpace(sparsePath), "/")
	if sparsePath == "" {
		return Record{}, errors.New("a sparse attachment needs its first path")
	}
	state := StateUnattached
	if required {
		state = StatePolicyPending
	}
	return s.begin(Record{
		ServerID: serverID, RepoID: repoID, LocalPath: localPath,
		DisplayName: folderName(localPath), State: state,
		Sparse: true, SparsePath: sparsePath,
	})
}

// BeginAnchorAttach starts an Explorer anchor: a sparse copy with nothing
// chosen yet. Every path arrives later, when someone opens it in Explorer.
func (s *Store) BeginAnchorAttach(serverID, repoID, localPath string, required bool) (Record, error) {
	state := StateUnattached
	if required {
		state = StatePolicyPending
	}
	return s.begin(Record{
		ServerID: serverID, RepoID: repoID, LocalPath: localPath,
		DisplayName: folderName(localPath), State: state,
		Sparse: true, Anchor: true,
	})
}

// MarkFullDepth records that a sparse working copy was deepened to the whole
// tree: from then on it is an ordinary attached copy.
func (s *Store) MarkFullDepth(serverID, repoID string) (Record, error) {
	var operationID string
	for _, record := range s.List() {
		if record.ServerID == serverID && record.RepoID == repoID && record.State == StateAttached {
			operationID = record.OperationID
			break
		}
	}
	if operationID == "" {
		return Record{}, errors.New("no attached working copy for this repository")
	}
	return s.update(operationID, func(record *Record) error {
		record.Sparse, record.SparsePath = false, ""
		return nil
	})
}

// BeginShelfAttach reserves a local sparse working copy for a projected
// upload shelf. The server URL and read-only access must already have been
// checked against the authoritative client view by the caller.
func (s *Store) BeginShelfAttach(serverID, repoID, repoURL, localPath string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The caller has verified the current server projection is a read-only
	// upload shelf. Old clients recorded an unapproved ordinary attach intent
	// for these shelves. Retire only that unstarted intent, never an approved
	// WC, an anchor, a policy request or a withdrawn repository. Keep its path
	// as history; neither the old folder nor its contents are adopted/deleted.
	retired := make(map[string]Record)
	for id, existing := range s.records {
		if existing.ServerID == serverID && existing.RepoID == repoID &&
			existing.State == StateUnattached && existing.Purpose == "" &&
			existing.RepoURL == "" && existing.Access == "" &&
			!existing.Anchor && !existing.Sparse && existing.SparsePath == "" &&
			!existing.RemoteDeletionObserved && !existing.RemoteCleanupStarted &&
			existing.PendingLocalPath == "" && existing.ShelfFetch == (ShelfFetch{}) {
			retired[id] = existing
			existing.State, existing.UpdatedAt = StateAbandoned, s.now().UTC()
			s.records[id] = existing
		}
	}
	record, err := s.beginLocked(Record{
		ServerID: serverID, RepoID: repoID, RepoURL: repoURL, Access: "r",
		Purpose: clientview.PurposeUploadShelf, LocalPath: localPath,
		DisplayName: folderName(localPath), State: StateAttaching,
	})
	if err != nil {
		for id, previous := range retired {
			s.records[id] = previous
		}
	}
	return record, err
}

// folderName is the presentable name of a working copy, or empty when the path
// carries none. It never invents one: an unnamable path leaves DisplayName
// unset so the reader falls back deliberately rather than on a guess.
func folderName(localPath string) string {
	trimmed := strings.TrimSpace(localPath)
	if trimmed == "" {
		return ""
	}
	base := filepath.Base(filepath.Clean(trimmed))
	if base == "." || base == string(filepath.Separator) || base == filepath.VolumeName(trimmed)+string(filepath.Separator) {
		return ""
	}
	return base
}

// EnsureConfiguredAttached imports a legacy/static config entry into the
// durable lifecycle store. A detach/delete tombstone wins over the unchanged
// config file, so restarting the daemon cannot silently reattach that WC.
func (s *Store) EnsureConfiguredAttached(serverID, repoID, repoURL, access, localPath, displayName string) (Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var tombstone Record
	for _, existing := range s.records {
		if existing.ServerID != serverID || existing.RepoID != repoID {
			continue
		}
		switch existing.State {
		case StateDetached, StateDeleted:
			if tombstone.OperationID == "" || existing.UpdatedAt.After(tombstone.UpdatedAt) {
				tombstone = existing
			}
		case StateError, StateAbandoned:
			continue
		default:
			return existing, false, nil
		}
	}
	if tombstone.OperationID != "" {
		return tombstone, false, nil
	}
	record, err := s.beginLocked(Record{
		ServerID: serverID, RepoID: repoID, RepoURL: repoURL, Access: access,
		DisplayName: strings.TrimSpace(displayName), LocalPath: localPath, State: StateAttached,
	})
	return record, err == nil, err
}

func (s *Store) begin(record Record) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginLocked(record)
}

func (s *Store) beginLocked(record Record) (Record, error) {
	if record.Anchor && s.anchorsRetired {
		return Record{}, errors.New("Explorer points are disabled until the client restarts after its update")
	}
	for _, existing := range s.records {
		if existing.ServerID == record.ServerID && existing.RepoID == record.RepoID && existing.RemoteDeletionObserved {
			return Record{}, errors.New("repository was withdrawn by server authority")
		}
	}
	if record.OperationID == "" {
		record.OperationID = uuid.NewString()
	}
	if strings.TrimSpace(record.LocalPath) != "" {
		record.LocalPath = filepath.Clean(record.LocalPath)
	}
	record.CreatedAt = s.now().UTC()
	record.UpdatedAt = record.CreatedAt
	if err := validate(record); err != nil {
		return Record{}, err
	}
	for _, existing := range s.records {
		if remoteCleanupOverlaps(existing, record.LocalPath) || remoteCleanupOverlaps(existing, record.PendingLocalPath) {
			return Record{}, errors.New("local folder still has pending metadata cleanup")
		}
		if terminal(existing.State) {
			// A terminal error claims no live checkout or attachment. Counting
			// it here would let one failed attempt (e.g. a transient
			// STORAGE_INSUFFICIENT that later clears server-side) permanently
			// block every future attempt at the same path or repo ID.
			continue
		}
		if existing.ServerID == record.ServerID && record.RepoID != "" && existing.RepoID == record.RepoID {
			return Record{}, errors.New("repository already has a local lifecycle record")
		}
		if pathsOverlap(existing.LocalPath, record.LocalPath) || (existing.PendingLocalPath != "" && pathsOverlap(existing.PendingLocalPath, record.LocalPath)) {
			return Record{}, errors.New("local path overlaps another FileES repository root")
		}
	}
	s.records[record.OperationID] = record
	if err := s.persist(); err != nil {
		delete(s.records, record.OperationID)
		return Record{}, err
	}
	return record, nil
}

func terminal(state State) bool {
	return state == StateError || state == StateDetached || state == StateDeleted || state == StateAbandoned
}

func (s *Store) MarkAttached(operationID, repoID string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.State == StateAttached && record.RepoID == repoID {
			return nil
		}
		if record.State != StateRequestPending && record.State != StateRepositoryCreated && record.State != StateAttaching && record.State != StateError {
			return errors.New("local repository operation cannot become attached")
		}
		if strings.TrimSpace(repoID) == "" || strings.ContainsAny(repoID, "/\\\x00\r\n\t ") {
			return errors.New("repository ID is invalid")
		}
		record.RepoID, record.State, record.LastError = repoID, StateAttached, ""
		record.LastErrorKey = ""
		return nil
	})
}

func (s *Store) MarkRepositoryCreated(operationID, repoID, repoURL string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		repoID, repoURL = strings.TrimSpace(repoID), strings.TrimSpace(repoURL)
		if record.State == StateRepositoryCreated && record.RepoID == repoID && record.RepoURL == repoURL {
			return nil
		}
		if record.State != StateRequestPending && record.State != StateRepositoryCreated && record.State != StateError {
			return errors.New("local repository operation cannot record a created repository")
		}
		if repoID == "" || strings.ContainsAny(repoID, "/\\\x00\r\n\t ") {
			return errors.New("created repository ID is invalid")
		}
		if !strings.HasPrefix(repoURL, "svn+ssh://") {
			return errors.New("created repository URL is invalid")
		}
		record.RepoID, record.RepoURL, record.Access = repoID, repoURL, "rw"
		record.State, record.LastError = StateRepositoryCreated, ""
		record.LastErrorKey = ""
		return nil
	})
}

// ResumeCreate clears the last provisioning failure without discarding the
// durable server-repository boundary. The daemon will reuse the provisioning
// journal and its existing repo_id/request IDs.
func (s *Store) ResumeCreate(operationID string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.State != StateRepositoryCreated {
			return errors.New("only a created repository can resume initial import")
		}
		record.LastError = ""
		record.LastErrorKey = ""
		return nil
	})
}

// Retry clears a durable local failure while preserving the operation and all
// of its request IDs. The caller must enqueue the same operation afterwards.
func (s *Store) Retry(operationID string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		switch record.State {
		case StateRequestPending, StateRepositoryCreated, StateAttaching, StateRelocating, StateReconciling, StateDetaching, StateDeleting:
			record.LastError = ""
			record.LastErrorKey = ""
			return nil
		case StateError:
			if record.RepoID == "" || record.RepoURL == "" || (record.Access != "r" && record.Access != "rw") {
				return errors.New("failed local operation has no resumable repository authority")
			}
			record.State, record.LastError = StateAttaching, ""
			record.LastErrorKey = ""
			return nil
		default:
			return errors.New("local repository operation does not require repair")
		}
	})
}

// Abandon releases only a failed local create/attach attempt. Delete and
// detach receipts are deliberately excluded: those operations have their own
// idempotent forward recovery and may have crossed an irreversible boundary.
func (s *Store) Abandon(operationID string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.State == StateAbandoned {
			return nil
		}
		if record.RepoID == "" {
			return errors.New("local operation with unknown server outcome cannot be abandoned")
		}
		if record.State != StateRepositoryCreated && record.State != StateError {
			return errors.New("only a failed create or attach operation can be abandoned")
		}
		record.State, record.LastError = StateAbandoned, ""
		record.LastErrorKey = ""
		record.PendingLocalPath = ""
		record.RelocationQueued = false
		record.RelocationAdoptExisting = false
		record.RelocationMoveExisting = false
		record.RelocationPreserveRecovery = false
		record.ReconcileOperationID = ""
		record.LoadDumpApplyIgnorePolicy = false
		record.LoadDumpKeepLastRevisions = nil
		return nil
	})
}

// AbandonForDroppedServer closes one unfinished create/attach/move operation
// of a server that this installation is removing without the server's
// confirmation (server.force_drop). Unlike Abandon it also takes an unknown
// server outcome: the server is leaving this client, so no later answer from
// it could be applied here anyway. Nothing on disk changes; the folder keeps
// whatever it holds. Refused: attached and detaching records (the ordinary
// local detach removes their metadata) and a requested deletion, which stays
// forward-only - inert while the server is detached, resumed if it returns.
func (s *Store) AbandonForDroppedServer(operationID string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		switch record.State {
		case StateAbandoned:
			return nil
		case StateAttached, StateDetaching, StateDeleting, StateDetached, StateDeleted:
			return errors.New("only an unfinished create, attach or move can be abandoned with its server")
		}
		record.State, record.LastError = StateAbandoned, ""
		record.LastErrorKey = ""
		record.PendingLocalPath = ""
		record.RelocationAdoptExisting = false
		record.RelocationMoveExisting = false
		record.RelocationPreserveRecovery = false
		record.ReconcileOperationID = ""
		record.LoadDumpApplyIgnorePolicy = false
		record.LoadDumpKeepLastRevisions = nil
		return nil
	})
}

// RepairCreatedRepositoryInput corrects user input that was corrupted before
// it crossed the daemon IPC boundary. It is intentionally limited to the
// durable post-CREATE_REPOSITORY/pre-import boundary: the server repository
// identity is retained, while no attached working copy can be silently moved.
func (s *Store) RepairCreatedRepositoryInput(operationID, displayName, localPath string) (Record, error) {
	displayName, localPath = strings.TrimSpace(displayName), filepath.Clean(localPath)
	return s.update(operationID, func(record *Record) error {
		if record.State != StateRepositoryCreated || record.RepoID == "" || record.RepoURL == "" {
			return errors.New("only a created repository awaiting initial import can be repaired")
		}
		if displayName == "" || strings.ContainsAny(displayName, "\x00\r\n") {
			return errors.New("repository display name is invalid")
		}
		if !filepath.IsAbs(localPath) || localPath == string(filepath.Separator) {
			return errors.New("repaired repository path must be an absolute non-root path")
		}
		for id, existing := range s.records {
			if id != operationID && !terminal(existing.State) && pathsOverlap(existing.LocalPath, localPath) {
				return errors.New("repaired repository path overlaps another FileES repository root")
			}
		}
		record.DisplayName, record.LocalPath, record.LastError = displayName, localPath, ""
		record.LastErrorKey = ""
		return nil
	})
}

func (s *Store) ApproveAttach(operationID, serverID, repoID, repoURL, access string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.Purpose == clientview.PurposeUploadShelf {
			return errors.New("upload shelf cannot use ordinary attachment approval")
		}
		if record.ServerID != serverID || record.RepoID != repoID {
			return errors.New("attachment approval does not match the persisted intent")
		}
		if record.State == StateAttaching && record.RepoURL == repoURL && record.Access == access {
			return nil
		}
		if record.State != StateUnattached && record.State != StatePolicyPending && record.State != StateError {
			return errors.New("local repository operation cannot start attachment")
		}
		record.State, record.LastError, record.RepoURL, record.Access = StateAttaching, "", repoURL, access
		record.LastErrorKey = ""
		return nil
	})
}

func (s *Store) MarkError(operationID string, cause error) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if cause == nil || strings.TrimSpace(cause.Error()) == "" {
			return errors.New("local repository error is required")
		}
		// Once CREATE_REPOSITORY succeeded, the record must keep owning both
		// its local path and server repository identity. Downgrading it to the
		// generic StateError would allow a retry to create a second orphan.
		if record.State != StateRepositoryCreated {
			record.State = StateError
		}
		record.LastError = cause.Error()
		record.LastErrorKey = ""
		var fault errcat.Fault
		if errors.As(cause, &fault) {
			record.LastErrorKey = string(fault.Key)
		}
		return nil
	})
}

func (s *Store) BeginRelocation(serverID, repoID, newLocalPath string, moveExisting bool) (Record, error) {
	return s.beginRelocation(serverID, repoID, newLocalPath, false, moveExisting, false, false)
}

func (s *Store) QueueRelocation(serverID, repoID, newLocalPath string) (Record, error) {
	return s.beginRelocation(serverID, repoID, newLocalPath, false, true, true, false)
}

func (s *Store) QueueRecoveryRelocation(serverID, repoID, newLocalPath string) (Record, error) {
	return s.beginRelocation(serverID, repoID, newLocalPath, false, true, true, true)
}

func (s *Store) BeginLocate(serverID, repoID, existingLocalPath string) (Record, error) {
	return s.beginRelocation(serverID, repoID, existingLocalPath, true, false, false, false)
}

// CurrentLifecycle selects the unique unfinished operation for this server/repo.
// Historical detach/delete/error records remain intact and cannot shadow it.
// The caller must still check its state; an in-progress detach is not attached.
func (s *Store) CurrentLifecycle(serverID, repoID string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentLifecycleLocked(serverID, repoID)
}

func (s *Store) currentLifecycleLocked(serverID, repoID string) (Record, error) {
	var current Record
	for _, record := range s.records {
		if record.ServerID != serverID || record.RepoID != repoID || terminal(record.State) {
			continue
		}
		if current.OperationID != "" {
			return Record{}, errors.New("repository has multiple active lifecycle records")
		}
		current = record
	}
	if current.OperationID == "" {
		return Record{}, os.ErrNotExist
	}
	return current, nil
}

func (s *Store) beginRelocation(serverID, repoID, newLocalPath string, adoptExisting, moveExisting, queued, preserveRecovery bool) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if adoptExisting && moveExisting {
		return Record{}, errors.New("relocation cannot adopt and move the same working copy")
	}
	newLocalPath = filepath.Clean(newLocalPath)
	record, err := s.currentLifecycleLocked(serverID, repoID)
	if err != nil {
		return Record{}, err
	}
	operationID := record.OperationID
	if record.ConversionID != "" {
		return Record{}, errors.New("working copy has a pending conversion")
	}
	if record.PublicationRelocationProof != "" {
		return Record{}, errors.New("publication location binding requires completion")
	}
	if record.RelocationCopyJournal != "" {
		return Record{}, errors.New("working copy has a pending cross-volume transfer or cleanup")
	}
	if (record.State == StateRelocating || record.RelocationQueued) && record.PendingLocalPath == newLocalPath && record.RelocationAdoptExisting == adoptExisting && record.RelocationMoveExisting == moveExisting {
		if record.RelocationPreserveRecovery != preserveRecovery {
			return Record{}, errors.New("queued relocation recovery consent differs")
		}
		return record, nil
	}
	if record.RelocationQueued {
		return Record{}, errors.New("repository already has a queued relocation")
	}
	for _, existing := range s.records {
		if remoteCleanupOverlaps(existing, newLocalPath) {
			return Record{}, errors.New("relocation target has pending metadata cleanup")
		}
	}
	if record.State != StateAttached {
		return Record{}, errors.New("only an attached repository can be relocated")
	}
	if !filepath.IsAbs(newLocalPath) || newLocalPath == string(filepath.Separator) {
		return Record{}, errcat.New("repo.locate_overlaps", nil, errors.New("relocation target must be an absolute disjoint non-root path"))
	}
	// Locate may reaffirm the current root after the drive or mount becomes
	// available again. A true relocation must remain disjoint.
	if pathsOverlap(record.LocalPath, newLocalPath) && !(adoptExisting && filepath.Clean(newLocalPath) == filepath.Clean(record.LocalPath)) {
		return Record{}, errcat.New("repo.locate_overlaps", nil, errors.New("relocation target must be an absolute disjoint non-root path"))
	}
	for id, existing := range s.records {
		if id != operationID && !terminal(existing.State) && (pathsOverlap(existing.LocalPath, newLocalPath) || (existing.PendingLocalPath != "" && pathsOverlap(existing.PendingLocalPath, newLocalPath))) {
			return Record{}, errcat.New("repo.locate_overlaps", nil, errors.New("relocation target overlaps another FileES repository root"))
		}
	}
	before := record
	record.State, record.PendingLocalPath, record.RelocationAdoptExisting, record.RelocationMoveExisting, record.LastError, record.UpdatedAt = StateRelocating, newLocalPath, adoptExisting, moveExisting, "", s.now().UTC()
	record.RelocationQueued = queued
	record.RelocationPreserveRecovery = preserveRecovery
	if queued {
		record.State = StateAttached
	}
	record.LastErrorKey = ""
	if err := validate(record); err != nil {
		return Record{}, err
	}
	s.records[operationID] = record
	if err := s.persist(); err != nil {
		s.records[operationID] = before
		return Record{}, err
	}
	return record, nil
}

func (s *Store) CompleteRelocation(operationID string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.State != StateRelocating || record.PendingLocalPath == "" {
			return errors.New("repository relocation is not in progress")
		}
		record.LocalPath, record.PendingLocalPath, record.RelocationAdoptExisting, record.RelocationMoveExisting, record.State, record.LastError = record.PendingLocalPath, "", false, false, StateAttached, ""
		record.RelocationQueued = false
		record.LastErrorKey = ""
		record.RelocationPreserveRecovery = false
		return nil
	})
}

func (s *Store) FailRelocation(operationID string, cause error) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.RelocationCopyJournal != "" {
			return errors.New("cross-volume receipt must be reconciled, not rolled back by path guessing")
		}
		if (record.State != StateRelocating && !(record.State == StateAttached && record.RelocationQueued)) || cause == nil || strings.TrimSpace(cause.Error()) == "" {
			return errors.New("active relocation and failure are required")
		}
		record.State, record.PendingLocalPath, record.RelocationAdoptExisting, record.RelocationMoveExisting, record.LastError = StateAttached, "", false, false, cause.Error()
		record.RelocationQueued = false
		record.LastErrorKey = "repo.locate_failed"
		record.RelocationPreserveRecovery = false
		record.PublicationRelocationSource, record.PublicationRelocationProof = "", ""
		var fault errcat.Fault
		if errors.As(cause, &fault) && fault.Code == "REPO-2010" {
			record.LastErrorKey = string(fault.Key)
		}
		return nil
	})
}

// BeginReconcile starts (or resumes, idempotently) the recheckout-in-place
// forced by a successful LOAD_REPOSITORY_DUMP. It never touches LocalPath —
// only the orchestration layer does, and only after building and verifying
// the replacement WC elsewhere first (LOAD_REPOSITORY_DUMP_CONCEPT.md §7).
func (s *Store) BeginReconcile(serverID, repoID string, applyIgnorePolicy bool, keepLastRevisions *int) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var operationID string
	for id, record := range s.records {
		if record.ServerID == serverID && record.RepoID == repoID && !terminal(record.State) {
			operationID = id
			break
		}
	}
	if operationID == "" {
		return Record{}, os.ErrNotExist
	}
	record := s.records[operationID]
	if record.State == StateReconciling && record.ReconcileOperationID != "" {
		return record, nil // resume the same attempt, not a new one
	}
	if record.RelocationCopyJournal != "" {
		return Record{}, errors.New("cross-volume cleanup must finish before reconciliation")
	}
	if record.State != StateAttached {
		return Record{}, errors.New("only an attached repository can be reconciled")
	}
	if record.RelocationQueued {
		return Record{}, errors.New("repository has a queued relocation")
	}
	before := record
	record.State = StateReconciling
	record.ReconcileOperationID = uuid.NewString()
	record.LoadDumpApplyIgnorePolicy = applyIgnorePolicy
	record.LoadDumpKeepLastRevisions = keepLastRevisions
	record.LastError = ""
	record.LastErrorKey = ""
	record.UpdatedAt = s.now().UTC()
	if err := validate(record); err != nil {
		return Record{}, err
	}
	s.records[operationID] = record
	if err := s.persist(); err != nil {
		s.records[operationID] = before
		return Record{}, err
	}
	return record, nil
}

func (s *Store) CompleteReconcile(operationID string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.State == StateAttached {
			return nil // idempotent replay after an already-completed reconcile
		}
		if record.State != StateReconciling {
			return errors.New("repository reconcile is not in progress")
		}
		record.State, record.ReconcileOperationID, record.LastError = StateAttached, "", ""
		record.LastErrorKey = ""
		record.LoadDumpApplyIgnorePolicy, record.LoadDumpKeepLastRevisions = false, nil
		return nil
	})
}

// FailReconcile is only valid before the orchestration's replacement WC has
// been swapped into LocalPath — the old WC is still there and still good,
// so returning to StateAttached is safe, the same guarantee FailRelocation
// gives. A crash after the swap but before CompleteReconcile is not a
// FailReconcile case: on restart the orchestration resumes the same
// ReconcileOperationID and must detect the swap already happened rather
// than repeat it (LOAD_REPOSITORY_DUMP_CONCEPT.md §8).
func (s *Store) FailReconcile(operationID string, cause error) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.State != StateReconciling || cause == nil || strings.TrimSpace(cause.Error()) == "" {
			return errors.New("active reconcile and failure are required")
		}
		record.State, record.ReconcileOperationID, record.LastError = StateAttached, "", cause.Error()
		record.LastErrorKey = ""
		record.LoadDumpApplyIgnorePolicy, record.LoadDumpKeepLastRevisions = false, nil
		return nil
	})
}

func (s *Store) BeginDetach(serverID, repoID string, deleteRepository bool) (Record, error) {
	if deleteRepository {
		return s.BeginDelete(serverID, repoID, "")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginDetachLocked(serverID, repoID, false)
}

// BeginDetachDeletingLocal is BeginDetach for a detachment that also moves the
// local folder to the recycle bin once its metadata is removed. The choice is
// recorded with the operation; a resumed detachment keeps it.
func (s *Store) BeginDetachDeletingLocal(serverID, repoID string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.beginDetachLocked(serverID, repoID, false)
	if err != nil || record.DeleteLocal {
		return record, err
	}
	before := s.records[record.OperationID]
	record.DeleteLocal = true
	record.UpdatedAt = s.now().UTC()
	s.records[record.OperationID] = record
	if err := s.persist(); err != nil {
		s.records[record.OperationID] = before
		return Record{}, err
	}
	return record, nil
}

// BeginDelete starts one durable repository deletion whether or not this
// client currently has a working copy attached. A remote-only deletion has no
// local path to clean; that absence is explicit state, not a fabricated temp
// directory. The server deletion receipt and recovery capability still cross
// exactly the same durable boundaries as an attached deletion.
func (s *Store) BeginDelete(serverID, repoID, displayName string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, record := range s.records {
		if record.ServerID != serverID || record.RepoID != repoID || terminal(record.State) {
			continue
		}
		return s.beginDetachLocked(serverID, repoID, true)
	}
	now := s.now().UTC()
	record := Record{
		OperationID: uuid.NewString(), ServerID: serverID, RepoID: repoID,
		DisplayName: strings.TrimSpace(displayName), State: StateDeleting,
		DetachOperationID: uuid.NewString(), DeleteRepository: true,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := validate(record); err != nil {
		return Record{}, err
	}
	s.records[record.OperationID] = record
	if err := s.persist(); err != nil {
		delete(s.records, record.OperationID)
		return Record{}, err
	}
	return record, nil
}

func (s *Store) beginDetachLocked(serverID, repoID string, deleteRepository bool) (Record, error) {
	var operationID string
	for id, record := range s.records {
		if record.ServerID == serverID && record.RepoID == repoID && !terminal(record.State) {
			operationID = id
			break
		}
	}
	if operationID == "" {
		return Record{}, os.ErrNotExist
	}
	record := s.records[operationID]
	if record.ConversionID != "" {
		return Record{}, errors.New("finish or roll back the working-copy conversion before detach")
	}
	if record.RelocationCopyJournal != "" {
		return Record{}, errors.New("cross-volume transfer or cleanup must finish before detach")
	}
	targetState := StateDetaching
	if deleteRepository {
		targetState = StateDeleting
	}
	if record.State == targetState && record.DeleteRepository == deleteRepository && record.DetachOperationID != "" {
		return record, nil
	}
	if record.State != StateAttached {
		return Record{}, errors.New("only an attached repository can be detached")
	}
	before := record
	record.State = targetState
	// A later explicit detach/delete supersedes a not-yet-started move.
	record.PendingLocalPath = ""
	record.RelocationQueued = false
	record.RelocationMoveExisting = false
	record.RelocationPreserveRecovery = false
	record.RelocationAdoptExisting = false
	record.DetachOperationID = uuid.NewString()
	record.DeleteRepository = deleteRepository
	record.ServerDeleteCompleted = false
	record.RetainUntil = ""
	record.RecoveryPrepared = false
	record.RecoveryKitPath = ""
	record.RecoveryDismissed = false
	record.LocalCleanupCompleted = false
	record.LastError = ""
	record.LastErrorKey = ""
	record.UpdatedAt = s.now().UTC()
	if err := validate(record); err != nil {
		return Record{}, err
	}
	s.records[operationID] = record
	if err := s.persist(); err != nil {
		s.records[operationID] = before
		return Record{}, err
	}
	return record, nil
}

// MarkServerDeleted records the server-authoritative result before any local
// metadata is touched. It is idempotent so a daemon restart can safely resume
// cleanup without replaying the destructive server request.
func (s *Store) MarkServerDeleted(operationID, retainUntil string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.State != StateDeleting || !record.DeleteRepository {
			return errors.New("repository deletion is not in progress")
		}
		parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(retainUntil))
		if err != nil {
			return errors.New("repository deletion retention deadline is invalid")
		}
		canonical := parsed.UTC().Format(time.RFC3339Nano)
		if record.ServerDeleteCompleted {
			if record.RetainUntil != canonical {
				return errors.New("repository deletion retention conflicts with prior receipt")
			}
			return nil
		}
		record.ServerDeleteCompleted = true
		record.RetainUntil = canonical
		record.LastError = ""
		record.LastErrorKey = ""
		return nil
	})
}

// MarkRecoveryPrepared binds the deleted repository to its local recovery
// capability. An empty kit path is valid when server retention is disabled
// and therefore no archive exists.
func (s *Store) MarkRecoveryPrepared(operationID, kitPath string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.State != StateDeleting || !record.ServerDeleteCompleted {
			return errors.New("server repository deletion is not complete")
		}
		if kitPath != "" && !filepath.IsAbs(kitPath) {
			return errors.New("repository recovery kit path must be absolute")
		}
		if record.RecoveryPrepared {
			if record.RecoveryKitPath != kitPath {
				return errors.New("repository recovery capability conflicts with prior receipt")
			}
			return nil
		}
		record.RecoveryPrepared = true
		record.RecoveryKitPath = filepath.Clean(kitPath)
		if kitPath == "" {
			record.RecoveryKitPath = ""
		}
		record.LastError = ""
		record.LastErrorKey = ""
		return nil
	})
}

// DismissRecovery persistently removes one repository recovery capability
// from this client's presentation. The retained archive is server-owned and
// deliberately untouched. detachOperationID is the public recovery operation
// ID carried by IPC; OperationID remains the lifecycle store's private key.
func (s *Store) DismissRecovery(serverID, repoID, detachOperationID string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var key string
	var record Record
	for operationID, candidate := range s.records {
		if candidate.ServerID == serverID && candidate.RepoID == repoID && candidate.DetachOperationID == detachOperationID {
			key, record = operationID, candidate
			break
		}
	}
	if key == "" {
		return Record{}, os.ErrNotExist
	}
	if !record.ServerDeleteCompleted || !record.RecoveryPrepared || record.RecoveryKitPath == "" || (record.State != StateDeleting && record.State != StateDeleted) {
		return Record{}, errors.New("repository recovery archive is not available")
	}
	retainUntil, err := time.Parse(time.RFC3339Nano, record.RetainUntil)
	if err != nil || !s.now().UTC().Before(retainUntil) {
		return Record{}, errors.New("repository recovery archive has expired")
	}
	if record.RecoveryDismissed {
		return record, nil
	}
	before := record
	record.RecoveryDismissed = true
	record.UpdatedAt = s.now().UTC()
	if err := validate(record); err != nil {
		return Record{}, err
	}
	s.records[key] = record
	if err := s.persist(); err != nil {
		s.records[key] = before
		return Record{}, err
	}
	return record, nil
}

func (s *Store) MarkLocalCleanupCompleted(operationID string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.State != StateDeleting || !record.ServerDeleteCompleted {
			return errors.New("server repository deletion is not complete")
		}
		record.LocalCleanupCompleted = true
		return nil
	})
}

func (s *Store) CompleteDetach(operationID string) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		switch record.State {
		case StateDetaching:
			record.State = StateDetached
		case StateDeleting:
			record.State = StateDeleted
		case StateDetached, StateDeleted:
			return nil
		default:
			return errors.New("repository detach is not in progress")
		}
		record.LastError = ""
		record.LastErrorKey = ""
		return nil
	})
}

func (s *Store) RecordDetachError(operationID string, cause error) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if record.State != StateDetaching && record.State != StateDeleting {
			return errors.New("repository detach is not in progress")
		}
		if cause == nil || strings.TrimSpace(cause.Error()) == "" {
			return errors.New("repository detach error is required")
		}
		record.LastError = cause.Error()
		record.LastErrorKey = ""
		return nil
	})
}

func (s *Store) update(operationID string, mutate func(*Record) error) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[operationID]
	if !ok {
		return Record{}, os.ErrNotExist
	}
	before := record
	if record.RemoteDeletionObserved {
		return Record{}, errors.New("repository was withdrawn by server authority")
	}
	if err := mutate(&record); err != nil {
		return Record{}, err
	}
	if !terminal(record.State) {
		for _, existing := range s.records {
			if existing.OperationID != record.OperationID && (remoteCleanupOverlaps(existing, record.LocalPath) || remoteCleanupOverlaps(existing, record.PendingLocalPath)) {
				return Record{}, errors.New("local folder still has pending metadata cleanup")
			}
		}
	}
	if record == before {
		return record, nil
	}
	record.UpdatedAt = s.now().UTC()
	if err := validate(record); err != nil {
		return Record{}, err
	}
	s.records[operationID] = record
	if err := s.persist(); err != nil {
		s.records[operationID] = before
		return Record{}, err
	}
	return record, nil
}

// SetExplorerShortcut changes presentation only, never attachment or bytes.
func (s *Store) SetExplorerShortcut(operationID string, visible bool) (Record, error) {
	return s.update(operationID, func(record *Record) error {
		if !record.Anchor || record.State != StateAttached || record.PendingLocalPath != "" {
			return errors.New("an attached virtual folder is required")
		}
		record.ExplorerShortcut = visible
		return nil
	})
}

func (s *Store) List() []Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Record, 0, len(s.records))
	for _, r := range s.records {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OperationID < out[j].OperationID })
	return out
}

// CheckAnchorRetirement refuses to retire anchor support while a point still
// exists or its lifecycle outcome is uncertain. A missing folder is not proof
// of a completed detach. The updater never detaches points on the user's behalf.
func (s *Store) CheckAnchorRetirement() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkAnchorRetirementLocked("")
}

// CheckServerAnchorRetirement protects this server's preference only.
// The updater retains the global CheckAnchorRetirement/RetireAnchors fence.
func (s *Store) CheckServerAnchorRetirement(serverID string) error {
	if serverID == "" {
		return errors.New("server ID is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkAnchorRetirementLocked(serverID)
}

// NeedsAnchorRetirement includes pending lifecycle and incomplete cleanup.
func (r Record) NeedsAnchorRetirement() bool {
	return r.ConversionID != "" || r.Anchor && r.State != StateDeleted &&
		!(r.State == StateDetached && (!r.RemoteDeletionObserved || r.LocalCleanupCompleted))
}

func (s *Store) checkAnchorRetirementLocked(serverID string) error {
	for _, r := range s.records {
		if (serverID != "" && r.ServerID != serverID) || !r.NeedsAnchorRetirement() {
			continue
		}
		return errors.New("this release has no Explorer point support; detach existing points and finish pending point operations before updating")
	}
	return nil
}

// RetireAnchors checks and fences new point creation under the same lock as
// BeginAnchorAttach. The fence lasts until restart, even if subsequent file
// installation fails: an updater may already have replaced part of the build.
func (s *Store) RetireAnchors() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkAnchorRetirementLocked(""); err != nil {
		return err
	}
	s.anchorsRetired = true
	return nil
}

func (s *Store) Get(operationID string) (Record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[operationID]
	return record, ok
}

func validate(r Record) error {
	if r.RelocationCopyJournal != "" && (!filepath.IsAbs(r.RelocationCopyJournal) || r.ConversionID != "") {
		return errors.New("invalid cross-volume relocation journal")
	}
	if err := validateConversionLifecycle(r); err != nil {
		return err
	}
	if r.Purpose != "" && r.Purpose != clientview.PurposeUploadShelf {
		return errors.New("local repository purpose is invalid")
	}
	if r.Purpose == clientview.PurposeUploadShelf && (r.Access != "r" || r.RepoID == "" || r.RepoURL == "") {
		return errors.New("upload shelf must have read-only repository authority")
	}
	if r.PreservedAlternatePath != "" && (!r.RemoteDeletionObserved || !filepath.IsAbs(r.PreservedAlternatePath)) {
		return errors.New("preserved relocation path exists outside remote deletion")
	}
	if r.PreservedCopyStatus != "" && (!r.RemoteDeletionObserved ||
		(r.PreservedCopyStatus != "clean" && r.PreservedCopyStatus != "changed" && r.PreservedCopyStatus != "unknown")) {
		return errors.New("invalid preserved working-copy status")
	}
	if r.RemoteCleanupStarted && (!r.RemoteDeletionObserved || r.PreservedCopyStatus == "") {
		return errors.New("remote cleanup requires a durable local inspection")
	}
	if r.RemoteDeletionObserved && (r.State != StateDetached || r.DeleteRepository || (r.LocalCleanupCompleted && !r.RemoteCleanupStarted)) {
		return errors.New("remote deletion receipt requires a preserved detached working copy")
	}
	if _, err := uuid.Parse(r.OperationID); err != nil {
		return errors.New("local repository operation ID must be UUID")
	}
	if strings.TrimSpace(r.ServerID) == "" || strings.ContainsAny(r.ServerID, "/\\\x00\r\n\t ") {
		return errors.New("local repository server ID is invalid")
	}
	remoteDelete := strings.TrimSpace(r.LocalPath) == "" && r.DeleteRepository && (r.State == StateDeleting || r.State == StateDeleted)
	if !remoteDelete && (!filepath.IsAbs(r.LocalPath) || filepath.Clean(r.LocalPath) == string(filepath.Separator)) {
		return errors.New("local repository path must be an absolute non-root path")
	}
	if r.RepoID == "" && r.DisplayName == "" {
		return errors.New("repository creation display name is required")
	}
	if r.RepoID != "" && strings.ContainsAny(r.RepoID, "/\\\x00\r\n\t ") {
		return errors.New("local repository ID is invalid")
	}
	if r.RepoURL != "" || r.Access != "" || r.State == StateAttaching {
		if !strings.HasPrefix(r.RepoURL, "svn+ssh://") || (r.Access != "r" && r.Access != "rw") {
			return errors.New("attached repository authority is invalid")
		}
	}
	switch r.State {
	case StateRequestPending, StateRepositoryCreated, StateUnattached, StatePolicyPending, StateAttaching, StateAttached, StateRelocating, StateReconciling, StateDetaching, StateDeleting, StateDetached, StateDeleted, StateError, StateAbandoned:
	default:
		return errors.New("local repository lifecycle state is invalid")
	}
	if r.State == StateRepositoryCreated {
		if r.RepoID == "" || r.RepoURL == "" || r.Access != "rw" {
			return errors.New("created repository lifecycle is incomplete")
		}
	}
	if r.RelocationQueued && ((r.State != StateAttached && r.State != StateRelocating) || !r.RelocationMoveExisting || r.RelocationAdoptExisting) {
		return errors.New("invalid queued relocation")
	}
	if r.RelocationPreserveRecovery && (!r.RelocationQueued || !r.RelocationMoveExisting || r.ConversionID != "") {
		return errors.New("recovery consent requires queued existing-copy relocation")
	}
	if r.PublicationRelocationProof != "" || r.PublicationRelocationSource != "" {
		if r.Anchor || r.Sparse || r.Purpose != "" || !filepath.IsAbs(r.PublicationRelocationSource) || len(r.PublicationRelocationProof) != 64 || strings.Trim(r.PublicationRelocationProof, "0123456789abcdef") != "" || (r.State != StateRelocating && r.State != StateAttached) {
			return errors.New("invalid private publication relocation binding")
		}
	}
	if r.State == StateRelocating || r.RelocationQueued {
		if r.RelocationAdoptExisting && r.RelocationMoveExisting {
			return errors.New("repository relocation mode is invalid")
		}
		if !filepath.IsAbs(r.PendingLocalPath) || r.PendingLocalPath == string(filepath.Separator) {
			return errors.New("repository relocation target is invalid")
		}
		sameRoot := filepath.Clean(r.LocalPath) == filepath.Clean(r.PendingLocalPath)
		if pathsOverlap(r.LocalPath, r.PendingLocalPath) && !(r.RelocationAdoptExisting && sameRoot) {
			return errors.New("repository relocation target is invalid")
		}
	} else if r.PendingLocalPath != "" || r.RelocationAdoptExisting || r.RelocationMoveExisting {
		return errors.New("repository relocation target exists outside relocation")
	}
	if r.State == StateReconciling {
		if _, err := uuid.Parse(r.ReconcileOperationID); err != nil {
			return errors.New("repository reconcile operation ID must be UUID")
		}
	} else if r.ReconcileOperationID != "" || r.LoadDumpApplyIgnorePolicy || r.LoadDumpKeepLastRevisions != nil {
		return errors.New("repository reconcile metadata exists outside reconcile")
	}
	if r.LoadDumpKeepLastRevisions != nil && *r.LoadDumpKeepLastRevisions < 1 {
		return errors.New("load dump keep_last_revisions must be at least 1")
	}
	if r.State == StateDetaching || r.State == StateDeleting || r.State == StateDetached || r.State == StateDeleted {
		if _, err := uuid.Parse(r.DetachOperationID); err != nil {
			return errors.New("repository detach operation ID must be UUID")
		}
		if (r.State == StateDeleting || r.State == StateDeleted) != r.DeleteRepository {
			return errors.New("repository deletion state is inconsistent")
		}
	} else if r.DetachOperationID != "" || r.DeleteRepository {
		return errors.New("repository detach metadata exists outside detach")
	}
	if r.ServerDeleteCompleted {
		if !r.DeleteRepository || (r.State != StateDeleting && r.State != StateDeleted) {
			return errors.New("server deletion receipt exists outside repository deletion")
		}
		if _, err := time.Parse(time.RFC3339Nano, r.RetainUntil); err != nil {
			return errors.New("repository deletion retention deadline is invalid")
		}
	} else if r.RetainUntil != "" || r.RecoveryPrepared || r.RecoveryKitPath != "" || r.RecoveryDismissed {
		return errors.New("repository recovery metadata exists before server deletion")
	}
	if r.RecoveryDismissed && (!r.RecoveryPrepared || r.RecoveryKitPath == "") {
		return errors.New("repository recovery dismissal exists without a local capability")
	}
	if r.RecoveryPrepared && r.RecoveryKitPath != "" && !filepath.IsAbs(r.RecoveryKitPath) {
		return errors.New("repository recovery kit path must be absolute")
	}
	if r.LocalProjectionDismissed && (!r.RemoteDeletionObserved || !r.LocalCleanupCompleted) {
		return errors.New("local projection dismissal requires completed remote cleanup")
	}
	if r.LocalCleanupCompleted && !r.RemoteDeletionObserved && (!r.ServerDeleteCompleted || !r.DeleteRepository || (r.State != StateDeleting && r.State != StateDeleted)) {
		return errors.New("local deletion cleanup receipt exists outside repository deletion")
	}
	if r.State == StateDeleted && (!r.ServerDeleteCompleted || !r.RecoveryPrepared || !r.LocalCleanupCompleted) {
		return errors.New("completed repository deletion is missing a durable boundary")
	}
	if r.CreatedAt.IsZero() || r.UpdatedAt.Before(r.CreatedAt) {
		return errors.New("local repository lifecycle timestamps are invalid")
	}
	return nil
}

func pathsOverlap(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	inside := func(root, target string) bool {
		rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
		return err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
	}
	return inside(a, b) || inside(b, a)
}

func (s *Store) persist() error {
	doc := document{Schema: Schema, Records: make([]Record, 0, len(s.records))}
	for _, r := range s.records {
		doc.Records = append(doc.Records, r)
	}
	sort.Slice(doc.Records, func(i, j int) bool { return doc.Records[i].OperationID < doc.Records[j].OperationID })
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".lifecycle-*.tmp")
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
	if err = os.Rename(tmp, s.path); err != nil {
		return err
	}
	return durable.SyncDirectory(filepath.Dir(s.path))
}
