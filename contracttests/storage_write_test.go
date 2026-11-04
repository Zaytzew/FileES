package contracttests

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	v1 "filees/pkg/reservation/v1"
)

func TestStorageWriteWireScopeAndLifetime(t *testing.T) {
	const repo = "11111111-1111-4111-8111-111111111111"
	now := time.Now().UTC()
	base := v1.Result{Schema: v1.StateSchema, RepoID: repo, RepositoryState: "active", Unknown: true, Reservations: []v1.Reservation{}}
	for _, signal := range []*v1.StorageWrite{nil, {State: "unknown"}, {State: "available", MeasuredAt: &now, ValidForSeconds: 180}, {State: "blocked", MeasuredAt: &now, ValidForSeconds: 1}} {
		base.StorageWrite = signal
		raw, _ := json.Marshal(base)
		if _, err := v1.ParseResult(raw); err != nil {
			t.Fatal(string(raw), err)
		}
		if signal == nil && strings.Contains(string(raw), "storage_write") {
			t.Fatal("legacy response changed")
		}
	}
	for _, signal := range []*v1.StorageWrite{{State: ""}, {State: "unknown", MeasuredAt: &now}, {State: "available", ValidForSeconds: 180}, {State: "blocked", MeasuredAt: &now, ValidForSeconds: 181}, {State: "available", MeasuredAt: &now, ValidForSeconds: 0}} {
		base.StorageWrite = signal
		raw, _ := json.Marshal(base)
		if _, err := v1.ParseResult(raw); err == nil {
			t.Fatal("accepted invalid signal", string(raw))
		}
	}
	for _, schema := range []string{v1.Schema, v1.StateSchema, v1.AutolockSchema} {
		r := v1.Request{Schema: schema, RepoID: repo, IncludeStorageWrite: true}
		if (r.Validate() == nil) != (schema != v1.Schema) {
			t.Fatal(r)
		}
		r.RepoID = ""
		if r.Validate() == nil {
			t.Fatal("server selector exposed storage", r)
		}
	}
	base.StorageWrite = &v1.StorageWrite{State: "unknown"}
	base.RepositoryState = "deleted"
	raw, _ := json.Marshal(base)
	if _, err := v1.ParseResult(raw); err == nil {
		t.Fatal("deleted repo carried write signal")
	}
}

func TestStorageWriteDiagnosticDoesNotChangeLockAuthority(t *testing.T) {
	const repo = "11111111-1111-4111-8111-111111111111"
	r := v1.Result{Schema: v1.StateSchema, RepoID: repo, RepositoryState: "active",
		AsOf: time.Now(), Generation: "1", Reservations: []v1.Reservation{},
		StorageWrite: &v1.StorageWrite{State: "unknown"},
		Detail:       v1.StorageWriteDetailPrefix + "monitor_unconfigured"}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := v1.ParseResult(raw)
	if err != nil || got.Unknown || got.Stale || v1.StorageWriteDiagnostic(got) != "monitor_unconfigured" {
		t.Fatal("storage uncertainty must not invalidate confirmed locks", got, err)
	}
	if strings.Contains(string(raw), "storage_write_reason") || strings.Contains(string(raw), "diagnostic") {
		t.Fatal("new fields would break existing strict clients", string(raw))
	}
	r.Detail = "storage_write:/etc/private-configuration"
	if v1.StorageWriteDiagnostic(r) != "" {
		t.Fatal("untrusted storage reason accepted")
	}
}
