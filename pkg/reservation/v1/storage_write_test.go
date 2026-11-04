package v1

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestStorageWriteDiagnosticCompatibilityAndDelta(t *testing.T) {
	view, results := batchFixture(1)
	id := BatchInventory(view)[0]
	r := results[id]
	r.StorageWrite = &StorageWrite{State: "unknown"}
	r.Detail = StorageWriteDetailPrefix + "monitor_unconfigured"
	results[id] = r
	raw, _ := json.Marshal(r)
	parsed, err := ParseResult(raw)
	if err != nil || StorageWriteDiagnostic(parsed) != "monitor_unconfigured" || parsed.Unknown || parsed.Stale {
		t.Fatal(parsed, err)
	}
	// Freeze the pre-change response fields to exercise its strict decoder,
	// rather than claiming compatibility from the new parser alone.
	var old struct {
		StorageWrite *struct {
			State           string `json:"state"`
			MeasuredAt      any    `json:"measured_at,omitempty"`
			ValidForSeconds int    `json:"valid_for_seconds"`
		} `json:"storage_write,omitempty"`
		PathOwnership   any    `json:"path_ownership,omitempty"`
		RepositoryState string `json:"repository_state"`
		Schema          string `json:"schema"`
		RepoID          string `json:"repo_id"`
		Reservations    any    `json:"reservations"`
		Stale           bool   `json:"stale"`
		Unknown         bool   `json:"unknown"`
		AsOf            any    `json:"as_of,omitempty"`
		Generation      string `json:"generation,omitempty"`
		Detail          string `json:"detail,omitempty"`
		ViewGeneration  int64  `json:"view_generation,omitempty"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&old); err != nil {
		t.Fatal("legacy envelope rejected diagnostic", err)
	}
	cache := map[string]Result{id: r}
	for _, reason := range []string{"monitor_unconfigured", "measurement_expired", ""} {
		req := BatchRequest{Schema: BatchSchema, Scope: BatchScope("lab", view), Known: map[string]string{id: BatchVersion(BatchScope("lab", view), cache[id])}}
		r.Detail = ""
		if reason != "" {
			r.Detail = StorageWriteDetailPrefix + reason
		}
		results[id] = r
		response := fixtureBatch(view, req, results)
		applied, err := ApplyBatch(req, response, "lab", view.ClientID, view.RealmID, cache)
		if err != nil || StorageWriteDiagnostic(applied[id]) != reason {
			t.Fatal("delta lost diagnostic", reason, applied, err)
		}
		cache = applied
	}
	for _, detail := range []string{"storage_write:/private/path", "storage_write:monitor_unconfigured\nsecret", "other failure"} {
		r.Detail = detail
		if StorageWriteDiagnostic(r) != "" {
			t.Fatal("untrusted diagnostic accepted", detail)
		}
	}
	r.Detail = StorageWriteDetailPrefix + "monitor_unconfigured"
	r.Unknown = true
	if StorageWriteDiagnostic(r) != "" {
		t.Fatal("storage reason replaced unreadable lock state")
	}
	r.Unknown = false
	r.StorageWrite = nil
	if StorageWriteDiagnostic(r) != "" {
		t.Fatal("unbound diagnostic accepted")
	}
}
