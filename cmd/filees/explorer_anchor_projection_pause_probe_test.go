//go:build windows && native_cfapi_probe && !nocfapi

package main

import (
	"context"
	"filees/pkg/client"
)

// Interrupt only an isolated fixture AFTER SVN has adopted its existing file.
// A new service must verify that same tracked object instead of rewinding it.
type anchorProjectionPauseProbe struct {
	anchorBatchProbeReader
	paused *bool
}

func (p anchorProjectionPauseProbe) UpdateAdoptPath(ctx context.Context, wc, rel string, revision int64) (string, error) {
	out, err := p.anchorBatchProbeReader.UpdateAdoptPath(ctx, wc, rel, revision)
	if err == nil && !*p.paused {
		*p.paused = true
		return out, client.ErrPullPaused
	}
	return out, err
}
