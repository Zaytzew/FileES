package commit

import (
	"context"
	"path/filepath"

	"filees/pkg/client"
)

// Called with the WC writer held. A single missing file can be a mixed-BASE
// remnant of an incoming move. Never reclassify a pending publication.
func (s *Service) blocksIncomingUpdate(ctx context.Context, wc string, status []client.StatusEntry) (bool, error) {
	if !BlocksUpdate(wc, status) {
		return false, nil
	}
	c, ok := s.Cli.(interface {
		ReceivedMissingFileRevision(context.Context, string, string, string) (int64, error)
		UpdateReceivedMissingFile(context.Context, string, string, int64) error
	})
	if !s.Anchor || !ok || s.cachePath == "" || HasUnresolvedCommit(wc) || HasPendingLocalTransaction(wc) || (s.SyncHeld != nil && s.SyncHeld()) {
		return true, nil
	}
	var source string
	for _, e := range status {
		if e.Conflicted {
			return true, nil
		}
		if e.Item != "missing" {
			continue
		}
		rel := filepath.ToSlash(e.Path)
		if source != "" || !safeIntentPath(rel) || (e.Props != "none" && e.Props != "normal") {
			return true, nil
		}
		source = rel
	}
	if source == "" {
		return true, nil
	}
	s.mu.Lock()
	pending := len(s.staging) != 0
	s.mu.Unlock()
	if pending {
		return true, nil
	}
	revision, err := c.ReceivedMissingFileRevision(ctx, wc, s.RepoURL, source)
	if err != nil {
		// Unavailable evidence leaves an ordinary local removal eligible for
		// publication through the existing blocked-update path.
		s.Logger.Warnf("checking incoming move for %q: %v", source, err)
		return true, nil
	}
	if revision == 0 {
		return true, nil
	}
	s.mu.Lock()
	pending = len(s.staging) != 0
	s.mu.Unlock()
	if pending || HasUnresolvedCommit(wc) || HasPendingLocalTransaction(wc) || (s.SyncHeld != nil && s.SyncHeld()) {
		return true, nil
	}
	if err := CheckAnchorIntegrity(wc, []string{"."}); err != nil {
		return true, err
	}
	if err := s.requireIdleCommitWriter(ctx, wc); err != nil {
		return true, err
	}
	if err := s.setWorkingCopyRecovery(wc, "running", nil); err != nil {
		return true, err
	}
	if err := c.UpdateReceivedMissingFile(ctx, wc, source, revision); err != nil {
		return true, err
	}
	after, err := s.Cli.Status(ctx, wc, nil)
	if err != nil {
		return true, err
	}
	for _, e := range after {
		if e.Conflicted {
			return true, nil
		}
	}
	return BlocksUpdate(wc, after), nil
}
