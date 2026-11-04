// Package v1 defines the transport-neutral wire protocol between a FileES
// desktop daemon and the remote FileES server's reservation-projection
// worker (cmd/filees-reservation-worker, invoked over the "filees
// reservation-v1" forced SSH command — see
// internal/servertool/client_entry.go and
// implementation notes (not distributed)).
//
// This is deliberately a separate, smaller protocol from pkg/control/v1:
// listing reservations is a read with no durable, retryable mutation
// semantics, so it does not need operation/request id tracking. Reusing
// pkg/control/v1's Ticket machinery for it would couple an unrelated read
// path to a much larger mutation-oriented contract for no benefit.
package v1

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"filees/pkg/clientview"
	"filees/pkg/pathownership"
	"github.com/google/uuid"
)

const Schema = "filees.reservation/v1"

// StateSchema explicitly opts into lifecycle facts on the existing state
// emitter. Legacy reservation requests/responses retain their exact shape.
const StateSchema = "filees.reservation/v2"

// AutolockSchema adds authoritative per-object ownership on the same broker
// request/response, without changing legacy reservation or lifecycle readers.
const AutolockSchema = "filees.reservation/v3"

// Reservation is one SVN lock as the server itself knows it — nothing more.
// Deliberately absent, and never to be added here:
//
//   - WorkingCopy: a client-local filesystem path. The server has no
//     concept of any client's own working copy layout.
//   - CanRelease / LocalChanges / ActivePassport: computed by comparing a
//     lock against one specific client's own passport manager state and
//     local file mtimes. Two different clients of the same realm can
//     legitimately compute different answers from the same lock — that
//     computation belongs entirely on the client side, as an overlay
//     applied after receiving a Result, never baked into the artifact.
//
// Comment is carried raw (not interpreted here) specifically so the client
// can run passport.ParseComment itself when building that overlay.
type Reservation struct {
	OwnerRealmID string `json:"owner_realm_id,omitempty"` // v3 canonical identity, never the editable comment
	Path         string `json:"path"`                     // repository-relative, slash-separated
	Token        string `json:"token"`
	OwnerID      string `json:"owner_id,omitempty"`
	Comment      string `json:"comment,omitempty"`
	CreatedAt    string `json:"created_at,omitempty"`
}

// Request asks the worker for the current reservation projection of one
// repository. The server derives which repository the authenticated client
// is even allowed to ask about from its own authz, exactly like every other
// control-plane request in this codebase — RepoID is a selector into that
// already-authorized set, not a capability grant by itself.
type Request struct {
	IncludeStorageCapacity bool   `json:"include_storage_capacity,omitempty"`
	IncludeStorageWrite    bool   `json:"include_storage_write,omitempty"`
	Schema                 string `json:"schema"`
	RepoID                 string `json:"repo_id"`
}

func (r Request) Validate() error {
	if r.IncludeStorageCapacity && (r.Schema != StateSchema || r.RepoID != "") {
		return errors.New("storage capacity requires the authenticated server selector")
	}
	if r.IncludeStorageWrite && (r.RepoID == "" || (r.Schema != StateSchema && r.Schema != AutolockSchema)) {
		return errors.New("storage write selector requires a v2/v3 repository")
	}
	if r.Schema != Schema && r.Schema != StateSchema && r.Schema != AutolockSchema {
		return errors.New("reservation request schema mismatch")
	}
	if r.Schema == StateSchema && r.RepoID == "" {
		return nil // authenticated server metadata, independent of repository access
	}
	if _, err := uuid.Parse(r.RepoID); err != nil {
		return errors.New("reservation request repo id must be a UUID")
	}
	return nil
}

// Result is the worker's answer. Exactly one of these is true, never a
// combination the caller has to guess between:
//
//   - fresh: Unknown=false, Stale=false — Reservations reflects a live
//     authority refresh that just succeeded.
//   - stale: Unknown=false, Stale=true — the live refresh failed, but a
//     prior confirmed artifact exists and is being replayed as-is.
//   - unknown: Unknown=true — the live refresh failed and no prior
//     artifact exists yet; Reservations is always empty and must never be
//     read as "confirmed zero".
type Result struct {
	StorageCapacity *StorageCapacity        `json:"storage_capacity,omitempty"`
	StorageWrite    *StorageWrite           `json:"storage_write,omitempty"`
	PathOwnership   *pathownership.Snapshot `json:"path_ownership,omitempty"`
	OwnershipDetail string                  `json:"ownership_detail,omitempty"`
	// Only the v2 server selector (empty RepoID) carries these current
	// operator-configured facts. They never change invitation identity.
	ServerID          string `json:"server_id,omitempty"`
	ServerDisplayName string `json:"server_display_name,omitempty"`
	// RepositoryState is present in v2/v3. "deleted" is authoritative
	// withdrawal from use, not a receipt for physical erasure or local cleanup.
	RepositoryState string        `json:"repository_state,omitempty"`
	Schema          string        `json:"schema"`
	RepoID          string        `json:"repo_id"`
	Reservations    []Reservation `json:"reservations"`
	Stale           bool          `json:"stale"`
	Unknown         bool          `json:"unknown"`
	AsOf            time.Time     `json:"as_of,omitempty"`
	Generation      string        `json:"generation,omitempty"`
	// Detail carries the live-refresh failure's cause when Stale or Unknown
	// is set, so the daemon can log the real reason (see
	// implementation notes (not distributed) §1.3a — the whole
	// point of this worker existing is that this must never again be
	// silently discarded).
	// For a readable active repository with unknown StorageWrite, it may instead
	// carry the fixed storage_write diagnostic vocabulary. Never overwrite a
	// reservation refresh failure or confuse storage uncertainty with lock state.
	Detail string `json:"detail,omitempty"`

	// The next two answer a question the client cannot answer for itself:
	// whether this server is still producing its view, as opposed to being
	// quiet. Both look identical from the client - the fetch succeeds, the
	// generation does not move, only the age grows - so no local threshold can
	// separate them. Measured on `manual` 2026-09-02: every lane accepted the
	// client, the sync reported no error, and the view had not been produced
	// since 23 August.
	//
	// They ride this result rather than a mechanism of their own because this
	// worker already loads the view to authorize the request, so the fact is
	// in hand and costs nothing. A second lane carrying the same fact would
	// drift from this one silently, which is the failure the matrix calls M8.
	//
	// A pointer, unlike AsOf above, and deliberately: omitempty does not omit
	// a zero time.Time, so a value type would put year one on the wire and a
	// consumer could not tell "the server did not say" from "the server said
	// never". This field exists precisely to make that distinction, so it has
	// to be able to be absent. AsOf keeps its existing shape; changing it is a
	// wider contract change than this one.
	ViewGeneration  int64      `json:"view_generation,omitempty"`
	ViewGeneratedAt *time.Time `json:"view_generated_at,omitempty"`
}

// decodeExactlyOne decodes exactly one JSON value from raw into v and
// rejects any further non-whitespace content after it — a second smuggled
// JSON value, or trailing garbage, must never be silently ignored on a
// protocol boundary.
func decodeExactlyOne(raw []byte, v any) error {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("reservation protocol: unexpected data after the JSON value")
	}
	return nil
}

func ParseRequest(raw []byte) (Request, error) {
	var req Request
	if err := decodeExactlyOne(raw, &req); err != nil {
		return Request{}, err
	}
	if err := req.Validate(); err != nil {
		return Request{}, err
	}
	return req, nil
}

func ParseResult(raw []byte) (Result, error) {
	var res Result
	if err := decodeExactlyOne(raw, &res); err != nil {
		return Result{}, err
	}
	if err := validateStorageWrite(res); err != nil {
		return Result{}, err
	}
	if res.StorageCapacity != nil {
		if res.Schema != StateSchema || res.RepoID != "" || res.StorageCapacity.Validate() != nil {
			return Result{}, errors.New("invalid server storage capacity")
		}
	}
	if res.Schema != Schema && res.Schema != StateSchema && res.Schema != AutolockSchema {
		return Result{}, errors.New("reservation result schema or repo id missing")
	}
	if err := validateOwnership(res); err != nil {
		return Result{}, err
	}
	if res.Schema == StateSchema && res.RepoID == "" {
		if strings.TrimSpace(res.ServerID) == "" || strings.ContainsAny(res.ServerID, "/\\\x00\r\n\t ") ||
			clientview.ValidateServerDisplayName(res.ServerDisplayName) != nil ||
			res.RepositoryState != "" || res.Unknown || res.Stale || len(res.Reservations) != 0 ||
			!res.AsOf.IsZero() || res.Generation != "" || res.Detail != "" ||
			res.ViewGeneration < 1 || res.ViewGeneratedAt == nil || res.ViewGeneratedAt.IsZero() {
			return Result{}, errors.New("invalid server metadata state")
		}
		return res, nil
	}
	if res.RepoID == "" || res.ServerID != "" || res.ServerDisplayName != "" {
		return Result{}, errors.New("server metadata outside v2 server selector")
	}
	if res.Schema == Schema && res.RepositoryState != "" {
		return Result{}, errors.New("legacy reservation result carries lifecycle state")
	}
	if res.Schema == StateSchema || res.Schema == AutolockSchema {
		if _, err := uuid.Parse(res.RepoID); err != nil {
			return Result{}, errors.New("state result repo id must be UUID")
		}
		switch res.RepositoryState {
		case "deleted":
			if res.Unknown || res.Stale || len(res.Reservations) != 0 ||
				!res.AsOf.IsZero() || res.Generation != "" || res.Detail != "" ||
				res.ViewGeneration < 1 || res.ViewGeneratedAt == nil || res.ViewGeneratedAt.IsZero() {
				return Result{}, errors.New("invalid terminal repository state")
			}
			return res, nil
		case "active":
		default:
			return Result{}, errors.New("invalid repository state")
		}
	}
	if res.Unknown {
		if res.Stale || len(res.Reservations) != 0 {
			return Result{}, errors.New("reservation result unknown must carry no data and not also be stale")
		}
		if !res.AsOf.IsZero() || res.Generation != "" {
			return Result{}, errors.New("reservation result unknown must not carry as_of/generation")
		}
		return res, nil
	}
	// Fresh or stale: both describe an actually-confirmed artifact, which
	// Store.Refresh always stamps with a real timestamp and a generation
	// starting at 1 — a zero value here means the worker built this Result
	// wrong, not a legitimate state this protocol has a name for.
	if res.AsOf.IsZero() || res.Generation == "" {
		return Result{}, errors.New("reservation result fresh/stale must carry a non-zero as_of and generation")
	}
	return res, nil
}
