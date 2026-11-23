package commit

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"filees/pkg/client"
	contract "filees/pkg/contract/v1"
	"filees/pkg/errcat"
)

const conflictReviewLimit = 16
const conflictReviewWriterWait = 3 * time.Second

// ReviewConflicts reads current SVN metadata under the WC observer guard.
// It does not resolve, reclassify the queue, or open files for comparison.
func (s *Service) ReviewConflicts(ctx context.Context) (*contract.ConflictReview, error) {
	if err := s.lockConflictReview(ctx, conflictReviewWriterWait); err != nil {
		if errors.Is(err, ErrLocalStatusBusy) {
			return nil, errcat.New(errcat.KeyConflictReviewBusy, nil, err)
		}
		return nil, errcat.New(errcat.KeyConflictReviewReadInterrupted, nil, err)
	}
	defer s.wcOpMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, errcat.New(errcat.KeyConflictReviewReadInterrupted, nil, err)
	}
	wc, repoID := s.wc, s.repoID
	if wc == "" || repoID == "" || s.Cli == nil || !s.workingCopyAvailable(wc) {
		return nil, errcat.New(errcat.KeyConflictReviewNotReady, nil, nil)
	}
	if s.workingRecoveryRequired.Load() {
		return nil, errcat.New(errcat.KeyConflictReviewLocalRecovery, nil, ErrWorkingCopyRecoveryPending)
	}
	if HasPendingLocalMutation(wc) {
		return nil, errcat.New(errcat.KeyConflictReviewLocalRecovery, nil, LocalMutationPendingError(wc))
	}
	if s.commitWriterBlocked {
		return nil, errcat.New(errcat.KeyConflictReviewWriterUnconfirmed, nil, nil)
	}
	rows, err := s.Cli.Status(ctx, wc, nil)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, errcat.New(errcat.KeyConflictReviewReadInterrupted, nil, err)
		}
		// Preserve SVN's typed cause for diagnostics. The server only exposes
		// numeric codes, not arbitrary subprocess output or file names.
		return nil, err
	}
	paths := workingCopyConflictPaths(rows)
	review := &contract.ConflictReview{RepoID: repoID, Total: len(paths), Conflicts: []contract.WorkingCopyConflict{}}
	reader, _ := s.Cli.(client.ConflictReader)
	for _, rel := range paths {
		if err := ctx.Err(); err != nil {
			return nil, errcat.New(errcat.KeyConflictReviewReadInterrupted, nil, err)
		}
		if !safeIntentPath(rel) {
			continue
		}
		result := contract.WorkingCopyConflict{Path: rel, Kind: "unknown"}
		if reader != nil {
			details, err := reader.ConflictDetails(ctx, wc, rel)
			if err == nil && len(details) == 1 {
				result.Kind = details[0].Type
			} else if err == nil && len(details) > 1 {
				result.Kind = "mixed"
			}
		}
		if result.Kind == "tree" {
			result.CaseSibling = s.conflictedCaseSibling(ctx, wc, rel)
		}
		review.Conflicts = append(review.Conflicts, result)
		if len(review.Conflicts) == conflictReviewLimit {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, errcat.New(errcat.KeyConflictReviewReadInterrupted, nil, err)
	}
	s.publishConflictCount(review.Total)
	return review, nil
}

// Only the explicit foreground review may wait. Background observers keep
// their nonblocking contract. Never enqueue a goroutine that would acquire
// the WC after its caller has timed out or cancelled.
func (s *Service) lockConflictReview(ctx context.Context, wait time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.wcOpMu.TryLock() {
		return nil
	}
	stillWaiting, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	ticks := time.NewTicker(50 * time.Millisecond)
	defer ticks.Stop()
	for {
		select {
		case <-stillWaiting.Done():
		case <-ticks.C:
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if stillWaiting.Err() != nil {
			return ErrLocalStatusBusy
		}
		if s.wcOpMu.TryLock() {
			return nil
		}
	}
}

func workingCopyConflictPaths(rows []client.StatusEntry) []string {
	var paths []string
	for _, row := range rows {
		if row.Conflicted || row.Item == "conflicted" || row.Props == "conflicted" {
			paths = append(paths, filepath.ToSlash(row.Path))
		}
	}
	paths = dedup(paths)
	sort.Strings(paths)
	return paths
}

func (s *Service) conflictedCaseSibling(ctx context.Context, wc, rel string) string {
	sibling := conflictCaseAlias(wc, rel)
	if sibling == "" {
		return ""
	}
	rows, err := s.Cli.Status(ctx, wc, []string{sibling})
	if err == nil && len(rows) == 1 && filepath.ToSlash(rows[0].Path) == sibling {
		switch rows[0].Item {
		case "normal", "modified", "conflicted":
			return sibling
		}
	}
	return ""
}

// A successful stat is not proof that the exact SVN name exists on disk.
// No reconciliation may mistake the bytes of a different physical spelling
// for a real variant of this conflict, even if SVN status is unavailable.
func conflictCaseAlias(wc, rel string) string {
	dir, base := path.Dir(rel), path.Base(rel)
	parent := wc
	if dir != "." {
		parent = filepath.Join(wc, filepath.FromSlash(dir))
		if _, err := intentSafePath(wc, cacheEntry{Rel: dir, Abs: parent}); err != nil {
			return ""
		}
	}
	info, err := os.Lstat(filepath.Join(parent, base))
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.Name() == base {
			return ""
		}
	}
	for _, entry := range entries {
		if !strings.EqualFold(base, entry.Name()) {
			continue
		}
		other, err := entry.Info()
		if err != nil || !other.Mode().IsRegular() || !os.SameFile(info, other) {
			continue
		}
		return path.Join(dir, entry.Name())
	}
	return ""
}
