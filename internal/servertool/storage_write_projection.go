package servertool

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"filees/internal/obsandbox"
	"filees/internal/storagewatch"
	reservationv1 "filees/pkg/reservation/v1"
	"filees/pkg/serverconfig"
)

// The forced-command dispatcher locks unveil before exec. Optional monitoring
// must not prevent legacy state requests when its files are absent or invalid.
func storageWriteReadPaths(configPath string) []obsandbox.Path {
	path := filepath.Join(filepath.Dir(configPath), "capacity-alerts.json")
	var paths []obsandbox.Path
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		// Preserve a readable malformed file as such under locked unveil;
		// hiding it would turn a configuration error into a false absence.
		paths = append(paths, obsandbox.Path{Label: "capacity-settings", Name: path, Perms: "r"})
	}
	settings, err := loadCapacityConfig(path)
	if err != nil {
		return paths
	}
	state := filepath.Join(settings.StateDir, "capacity.json")
	if info, err := os.Stat(state); err == nil && info.Mode().IsRegular() {
		paths = append(paths, obsandbox.Path{Label: "capacity-observation", Name: state, Perms: "r"})
	}
	return paths
}

// Called only after the existing broker has authorized an active repository.
// This gate emits no counters. The separate opt-in server selector exposes
// repository-store capacity only, never paths, device IDs or incident text.
func attachStorageWrite(configPath string, c serverconfig.Config, req reservationv1.Request, result *reservationv1.Result) {
	if !req.IncludeStorageWrite || result.RepositoryState != "active" {
		return
	}
	storage, reason := inspectStorageWrite(configPath, c, req.RepoID, time.Now(), storagewatch.Native{}.Device)
	result.StorageWrite = storage
	if reason != "" && !result.Unknown && !result.Stale && result.Detail == "" {
		result.Detail = reservationv1.StorageWriteDetailPrefix + reason
	}
}

func projectStorageWrite(configPath string, c serverconfig.Config, repoID string, now time.Time, device func(string) (uint64, error)) *reservationv1.StorageWrite {
	storage, _ := inspectStorageWrite(configPath, c, repoID, now, device)
	return storage
}

func inspectStorageWrite(configPath string, c serverconfig.Config, repoID string, now time.Time, device func(string) (uint64, error)) (*reservationv1.StorageWrite, string) {
	unknown := func(reason string) (*reservationv1.StorageWrite, string) {
		return &reservationv1.StorageWrite{State: "unknown"}, reason
	}
	// A durable stop is current policy, not an available-space observation.
	// It remains visible even if monitoring settings disappear or expire.
	if held, err := (storagewatch.Gate{Root: c.Activation.Root}).Held(); err != nil {
		return unknown("gate_unavailable")
	} else if held {
		measured := now.UTC()
		return &reservationv1.StorageWrite{State: "blocked", MeasuredAt: &measured, ValidForSeconds: int(storagewatch.ObservationTTL / time.Second)}, ""
	}
	settings, err := loadCapacityConfig(filepath.Join(filepath.Dir(configPath), "capacity-alerts.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return unknown("monitor_unconfigured")
		}
		return unknown("monitor_unavailable")
	}
	state, err := storagewatch.Load(filepath.Join(settings.StateDir, "capacity.json"), settings.Realm, settings.Email)
	if err != nil {
		return unknown("measurement_unavailable")
	}
	if state.Observation == nil {
		return unknown("measurement_missing")
	}
	if now.Before(state.Observation.MeasuredAt) {
		return unknown("measurement_future")
	}
	if state.Observation.MeasuredAt.Add(storagewatch.ObservationTTL).Sub(now) < time.Second {
		return unknown("measurement_expired")
	}
	// A normal desktop publication writes FSFS and its server-side authority
	// records. Do not gate it on unrelated public-download or mobile buffers.
	paths := []string{filepath.Join(c.Repositories.Root, repoID), c.Repositories.ResultsRoot,
		c.Activation.ServiceRepository, c.Activation.ServiceWorkingCopy, c.Activation.Root}
	var devices []uint64
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return unknown("volume_unavailable")
		}
		id, err := device(path)
		if err != nil {
			return unknown("volume_unavailable")
		}
		devices = append(devices, id)
	}
	status, measured, remaining := state.Observation.WriteState(devices, now)
	seconds := int(remaining / time.Second) // round down, never extend lifetime
	if status == "unknown" || seconds < 1 {
		return unknown("volume_unobserved")
	}
	return &reservationv1.StorageWrite{State: status, MeasuredAt: &measured, ValidForSeconds: seconds}, ""
}
