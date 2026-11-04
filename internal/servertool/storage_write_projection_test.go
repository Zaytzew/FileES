package servertool

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filees/internal/storagewatch"
	v1 "filees/pkg/reservation/v1"
	"filees/pkg/reservationclient"
	"filees/pkg/serverconfig"
	"github.com/google/uuid"
)

func TestStorageWriteProjectionScopeFreshnessAndPrivacy(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "server.json")
	settings := capacityConfig{Schema: "filees.capacity-alerts/v1", Realm: uuid.NewString(), Email: "private@example.test", StateDir: root, Policy: storagewatch.DefaultPolicy()}
	raw, _ := json.Marshal(settings)
	if err := os.WriteFile(filepath.Join(root, "capacity-alerts.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := storagewatch.Load(filepath.Join(root, "capacity.json"), settings.Realm, settings.Email)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p := storagewatch.Policy{WarningPercent: 15, CriticalPercent: 5, HysteresisPercent: 2, WarningBytes: 100, CriticalBytes: 25, HysteresisBytes: 10}
	if err := s.Observe([]storagewatch.Volume{{Device: 1, Sample: storagewatch.Sample{Total: 1000, Available: 800}}, {Device: 2, Sample: storagewatch.Sample{Total: 1000, Available: 1}}}, p, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(filepath.Join(root, "capacity.json")); err != nil {
		t.Fatal(err)
	}
	c := serverconfig.Config{}
	c.Repositories.Root = root
	c.Repositories.ResultsRoot = root
	c.Activation.Root = root
	c.Activation.ServiceRepository = root
	c.Activation.ServiceWorkingCopy = root
	device := func(path string) (uint64, error) {
		if filepath.Base(path) == "low" {
			return 2, nil
		}
		return 1, nil
	}
	for _, tc := range []struct {
		repo string
		at   time.Time
		want string
	}{{"ok", now, "available"}, {"low", now, "blocked"}, {"low", now.Add(3 * time.Minute), "unknown"}, {"ok", now.Add(-time.Second), "unknown"}} {
		got := projectStorageWrite(configPath, c, tc.repo, tc.at, device)
		if got.State != tc.want {
			t.Fatalf("%+v: %+v", tc, got)
		}
		raw, _ := json.Marshal(got)
		for _, private := range []string{root, settings.Email, "device", "available_bytes"} {
			if strings.Contains(string(raw), private) {
				t.Fatal("private data on wire", string(raw))
			}
		}
	}
	for _, probe := range []func(string) (uint64, error){func(string) (uint64, error) { return 3, nil }, func(string) (uint64, error) { return 0, errors.New("denied") }} {
		if got := projectStorageWrite(configPath, c, "ok", now, probe); got.State != "unknown" {
			t.Fatal(got)
		}
	}
	for _, state := range []string{"active", "deleted"} {
		result := v1.Result{RepositoryState: state}
		attachStorageWrite(configPath, c, v1.Request{}, &result)
		if result.StorageWrite != nil {
			t.Fatal("unsolicited storage signal")
		}
	}
	if err := (storagewatch.Gate{Root: root}).Hold(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "capacity-alerts.json")); err != nil {
		t.Fatal(err)
	}
	if got := projectStorageWrite(configPath, c, "ok", now.Add(time.Hour), device); got.State != "blocked" {
		t.Fatal("durable stop lost after settings removal", got)
	}
	if err := (storagewatch.Gate{Root: root}).Resume(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "capacity-alerts.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "capacity.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := projectStorageWrite(configPath, c, "ok", now, device); got.State != "unknown" {
		t.Fatal(got)
	}
}

func TestStorageWriteMaintenanceRecoveryRequiresFreshMonitor(t *testing.T) {
	const repoID = "cd591bfe-7270-5e0b-b2db-c9bf46aebe4a"
	root := t.TempDir()
	configPath := filepath.Join(root, "server.json")
	c := serverconfig.Config{}
	c.Repositories.Root, c.Repositories.ResultsRoot = root, root
	c.Activation.Root, c.Activation.ServiceRepository, c.Activation.ServiceWorkingCopy = root, root, root
	gate := storagewatch.Gate{Root: root}
	cache := filepath.Join(t.TempDir(), "view.json")
	now := time.Now().UTC()
	device := func(string) (uint64, error) { return 1, nil }
	observe := func(wantState, wantReason string, wantHeld bool) {
		t.Helper()
		s, reason := inspectStorageWrite(configPath, c, repoID, now, device)
		if s.State != wantState || reason != wantReason {
			t.Fatalf("state=%+v reason=%q want=%s/%s", s, reason, wantState, wantReason)
		}
		r := v1.Result{Schema: v1.AutolockSchema, RepoID: repoID, RepositoryState: "active", StorageWrite: s}
		if err := reservationclient.ObserveStorage(cache, "lab", repoID, r, time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if held, err := reservationclient.StorageBlocked(cache, "lab", repoID); err != nil || held != wantHeld {
			t.Fatalf("hold=%t err=%v want=%t", held, err, wantHeld)
		}
	}
	if err := gate.Hold(); err != nil {
		t.Fatal(err)
	}
	observe("blocked", "", true)
	if err := gate.Resume(); err != nil {
		t.Fatal(err)
	}
	// Reopening the server is not proof of measured storage health. This exact
	// missing-monitor transition stranded the ZUGA latch after maintenance.
	observe("unknown", "monitor_unconfigured", true)
	r := v1.Result{Schema: v1.AutolockSchema, RepoID: repoID, RepositoryState: "active"}
	attachStorageWrite(configPath, c, v1.Request{RepoID: repoID, IncludeStorageWrite: true}, &r)
	if v1.StorageWriteDiagnostic(r) != "monitor_unconfigured" || r.Unknown || r.Stale {
		t.Fatal("storage diagnostic confused with lock failure", r)
	}
	settings := capacityConfig{Schema: "filees.capacity-alerts/v1", Realm: uuid.NewString(), Email: "private@example.test", StateDir: root, Policy: storagewatch.DefaultPolicy()}
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "capacity-alerts.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	observe("unknown", "measurement_missing", true)
	state, err := storagewatch.Load(filepath.Join(root, "capacity.json"), settings.Realm, settings.Email)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.Observe([]storagewatch.Volume{{Device: 1, Sample: storagewatch.Sample{Total: 1 << 40, Available: 1 << 39}}}, settings.Policy, now.Add(-4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(filepath.Join(root, "capacity.json")); err != nil {
		t.Fatal(err)
	}
	observe("unknown", "measurement_expired", true)
	if err := state.Observe([]storagewatch.Volume{{Device: 1, Sample: storagewatch.Sample{Total: 1 << 40, Available: 1 << 39}}}, settings.Policy, now); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(filepath.Join(root, "capacity.json")); err != nil {
		t.Fatal(err)
	}
	observe("available", "", false)
}

func TestStorageWriteDiagnosticPreservesOtherFailures(t *testing.T) {
	root := t.TempDir()
	c := serverconfig.Config{}
	c.Activation.Root = root
	for _, r := range []v1.Result{
		{RepositoryState: "active", Unknown: true, Detail: "existing lock query failure"},
		{RepositoryState: "active", Stale: true, Detail: "existing lock query failure"},
		{RepositoryState: "active", Detail: "existing ownership detail"},
	} {
		old := r.Detail
		attachStorageWrite(filepath.Join(root, "server.json"), c, v1.Request{IncludeStorageWrite: true}, &r)
		if r.Detail != old || r.StorageWrite.State != "unknown" {
			t.Fatal("storage diagnostic overwrote another lane", r)
		}
	}
}

func TestStorageWriteDiagnosticReasonsAreBounded(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "server.json")
	settings := capacityConfig{Schema: "filees.capacity-alerts/v1", Realm: uuid.NewString(), Email: "private@example.test", StateDir: root, Policy: storagewatch.DefaultPolicy()}
	raw, _ := json.Marshal(settings)
	if err := os.WriteFile(filepath.Join(root, "capacity-alerts.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	state, err := storagewatch.Load(filepath.Join(root, "capacity.json"), settings.Realm, settings.Email)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := state.Observe([]storagewatch.Volume{{Device: 1, Sample: storagewatch.Sample{Total: 1 << 40, Available: 1 << 39}}}, settings.Policy, now); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(filepath.Join(root, "capacity.json")); err != nil {
		t.Fatal(err)
	}
	c := serverconfig.Config{}
	c.Repositories.Root, c.Repositories.ResultsRoot = root, root
	c.Activation.Root, c.Activation.ServiceRepository, c.Activation.ServiceWorkingCopy = root, root, root
	for _, tc := range []struct {
		at   time.Time
		dev  uint64
		err  error
		want string
	}{
		{now.Add(-time.Second), 1, nil, "measurement_future"},
		{now.Add(3*time.Minute - time.Millisecond), 1, nil, "measurement_expired"},
		{now, 2, nil, "volume_unobserved"},
		{now, 0, errors.New("private path: " + root), "volume_unavailable"},
	} {
		s, reason := inspectStorageWrite(path, c, "repo", tc.at, func(string) (uint64, error) { return tc.dev, tc.err })
		if s.State != "unknown" || reason != tc.want || strings.Contains(reason, root) {
			t.Fatal(s, reason)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "capacity.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, reason := inspectStorageWrite(path, c, "repo", now, nil); reason != "measurement_unavailable" {
		t.Fatal(reason)
	}
	if err := os.WriteFile(filepath.Join(root, "capacity-alerts.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, reason := inspectStorageWrite(path, c, "repo", now, nil); reason != "monitor_unavailable" {
		t.Fatal(reason)
	}
	if paths := storageWriteReadPaths(path); len(paths) != 1 || paths[0].Perms != "r" {
		t.Fatal("bad settings hidden from read", paths)
	}
}
