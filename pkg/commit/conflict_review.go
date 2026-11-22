package commit

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"filees/pkg/client"
	contract "filees/pkg/contract/v1"
)

const conflictReviewLimit = 16

// ReviewConflicts reads current SVN metadata under the WC observer guard.
// It does not resolve, reclassify the queue, or open files for comparison.
func (s *Service) ReviewConflicts(ctx context.Context) (*contract.ConflictReview, error) {
	review := &contract.ConflictReview{RepoID: s.repoID, Conflicts: []contract.WorkingCopyConflict{}}
	err := s.withLocalStatus(ctx, s.wc, func() ([]client.StatusEntry, error) {
		return s.Cli.Status(ctx, s.wc, nil)
	}, func(rows []client.StatusEntry) error {
		paths := workingCopyConflictPaths(rows)
		review.Total = len(paths)
		reader, _ := s.Cli.(client.ConflictReader)
		for _, rel := range paths {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !safeIntentPath(rel) {
				continue
			}
			result := contract.WorkingCopyConflict{Path: rel, Kind: "unknown"}
			if reader != nil {
				details, err := reader.ConflictDetails(ctx, s.wc, rel)
				if err == nil && len(details) == 1 {
					result.Kind = details[0].Type
				} else if err == nil && len(details) > 1 {
					result.Kind = "mixed"
				}
			}
			if result.Kind == "tree" {
				result.CaseSibling = s.conflictedCaseSibling(ctx, s.wc, rel)
			}
			review.Conflicts = append(review.Conflicts, result)
			if len(review.Conflicts) == conflictReviewLimit {
				break
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		s.publishConflictCount(review.Total)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return review, nil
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
