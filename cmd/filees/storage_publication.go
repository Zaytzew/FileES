package main

import (
	"context"
	"errors"
	"filees/pkg/errcat"
	"filees/pkg/reposupervisor"
	reservationv1 "filees/pkg/reservation/v1"
	"filees/pkg/reservationclient"
)

// No network request here: the existing state lane persists authoritative risk.
// Reads/recovery keep running while only admission of a new publication waits.
func (c *reservationProjectionCoordinator) CheckStorage(ctx context.Context, key reposupervisor.Key) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.profiles[key.ServerID]
	if !ok {
		return errcat.New(errcat.KeyServerStorageConfirmationUnavailable, nil, nil)
	}
	blocked, err := reservationclient.StorageBlocked(p.CachePath, key.ServerID, key.RepoID)
	if err == nil {
		err = c.results[key].storageErr
	}
	if blocked || err != nil {
		cached := c.results[key]
		if err == nil && (!cached.present || cached.offline || cached.result.StorageWrite == nil || cached.result.StorageWrite.State == "unknown") {
			reason := "state_unavailable"
			if cached.present && !cached.offline {
				if diagnostic := reservationv1.StorageWriteDiagnostic(cached.result); diagnostic != "" {
					reason = diagnostic
				}
			}
			key := errcat.KeyServerStorageConfirmationUnavailable
			if reason == "monitor_unconfigured" {
				key = errcat.KeyServerStorageMonitorUnconfigured
			}
			return errcat.New(key, map[string]string{"reason": reason}, errors.New("storage confirmation: "+reason))
		}
		return errcat.New(errcat.KeyServerStorageHeld, nil, err)
	}
	return nil
}
