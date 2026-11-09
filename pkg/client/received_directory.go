package client

import (
	"context"
	"errors"
	"strconv"
)

// ReconcileEmptyIncomingDirectory is an offline WC operation, not proof of
// remote absence. The coordinator must supply a complete bound remote view,
// fence local work and persist its selected observations before calling it.
func (c *execClient) ReconcileEmptyIncomingDirectory(ctx context.Context, wc, repoURL, rel string, revision int64) error {
	if !nativeWCOps(c) {
		return errors.New("received directory reconciliation requires native SVN")
	}
	if err := c.nativeRequireFeature(ctx, "reconcile_empty_incoming_delete_v1"); err != nil {
		return err
	}
	rels, err := nativeRelatives(wc, []string{rel})
	if err != nil || len(rels) != 1 || rels[0] != rel || revision < 1 {
		return errors.New("invalid received directory selection")
	}
	info, err := c.nativeInfo(ctx, wc, "")
	if err != nil {
		return err
	}
	if info.URL != repoURL || info.ReposUUID == "" || info.Revision != revision {
		return errors.New("received directory WC binding changed")
	}
	raw, err := c.nativeRun(ctx, wc, "reconcile-empty-incoming-delete", "--wc", wc,
		"--url", repoURL, "--uuid", info.ReposUUID, "--revision", strconv.FormatInt(revision, 10), "--", rel)
	if err != nil {
		return err
	}
	if raw["state"] != "reconciled" {
		return errors.New("received directory reconciliation has no complete receipt")
	}
	return nil
}
