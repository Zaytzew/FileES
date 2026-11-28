package commit

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filees/pkg/client"
	"filees/pkg/errmap"
)

type offlineVersions interface {
	HistoryEnabled() bool
	OfflineFileBase(context.Context, string, string, string) (string, int64, error)
	HistoryFetchFile(context.Context, string, int64, string) (int64, error)
}

func plainModification(row client.StatusEntry) bool {
	return row.Item == "modified" && !row.Conflicted && (row.Props == "normal" || row.Props == "none")
}

// Called under pull admission after a successful ordinary startup update,
// before scans and publication start. A restored queue has priority.
func (s *Service) ReconcileOfflineFiles(ctx context.Context, wc string, before []client.StatusEntry) {
	versions, ok := s.Cli.(offlineVersions)
	if !ok || !versions.HistoryEnabled() || s.Anchor || s.CapturePublication == nil || s.RepoURL == "" {
		return
	}
	var paths []string
	for _, row := range before {
		if plainModification(row) && safeIntentPath(filepath.ToSlash(row.Path)) {
			paths = append(paths, filepath.ToSlash(row.Path))
		}
	}
	if len(paths) == 0 || HasUnresolvedCommit(wc) || HasPendingLocalMutation(wc) {
		return
	}
	raw, err := os.ReadFile(filepath.Join(wc, ".filees", "commit_cache", "cache.json"))
	var queued []cacheEntry
	var receipts []intentReceipt
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	if err == nil {
		if err := decodeIntentCache(raw, &queued, &receipts); err != nil || len(queued) > 0 {
			return
		}
	}
	for _, rel := range paths {
		if ctx.Err() != nil {
			return
		}
		if err := s.reconcileOfflineFile(ctx, wc, rel, versions); err != nil {
			s.Logger.Warnf("offline reconciliation of %s: %v", rel, err)
		}
	}
}

func (s *Service) reconcileOfflineFile(ctx context.Context, wc, rel string, versions offlineVersions) error {
	abs, err := intentSafePath(wc, cacheEntry{Rel: rel, Abs: filepath.Join(wc, filepath.FromSlash(rel))})
	if err != nil {
		return err
	}
	info, err := os.Lstat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	snapshot, err := s.CapturePublication([]string{rel})
	if err != nil {
		return err
	}
	if snapshot == nil || len(snapshot.Entries) != 1 {
		return nil
	}
	seen := snapshot.Entries[0]
	// A new edit since the last observation belongs to normal publication.
	if seen.Path != rel || !seen.Present || seen.IsDir || seen.Size != info.Size() || seen.Mtime != info.ModTime().Unix() {
		return nil
	}
	isModified := func() (bool, error) {
		rows, err := s.Cli.Status(ctx, wc, []string{rel})
		return len(rows) == 1 && filepath.ToSlash(rows[0].Path) == rel && plainModification(rows[0]), err
	}
	if dirty, err := isModified(); err != nil || !dirty {
		return err
	}
	_, localHash, err := intentFileHash(ctx, abs)
	if err != nil {
		return err
	}
	url, rev, err := versions.OfflineFileBase(ctx, wc, s.RepoURL, rel)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Join(wc, ".filees"), "offline-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	incoming := filepath.Join(tmp, "incoming")
	if _, err = versions.HistoryFetchFile(ctx, url, rev, incoming); err != nil {
		return err
	}
	_, serverHash, err := intentFileHash(ctx, incoming)
	if err != nil {
		return err
	}
	if localHash == serverHash {
		// A clean equal file never reaches this branch. Let SVN refresh a
		// still-modified node through its ordinary, edit-preserving update.
		out, err := s.Cli.UpdateDepthEmpty(ctx, wc, []string{rel})
		s.ReconcileUpdateConflicts(ctx, wc, out)
		if err != nil {
			return err
		}
		return s.verifyOfflineFileClean(ctx, wc, rel)
	}
	// The scanner already observed this path with the same size and time.
	// If its last bytes match the server, only the local side has changed.
	// Otherwise the common base is unknown or both sides diverged. Preserve
	// the actual displaced file rather than publishing it over HEAD.
	localOnly := false
	if seen.MD5 != "" {
		f, err := os.Open(incoming)
		if err != nil {
			return err
		}
		h := md5.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return err
		}
		localOnly = strings.EqualFold(seen.MD5, hex.EncodeToString(h.Sum(nil)))
	}
	if lock, err := s.Cli.LockInfo(ctx, wc, rel); err != nil || lock != nil {
		return err
	}
	again, revision, err := versions.OfflineFileBase(ctx, wc, s.RepoURL, rel)
	if err != nil || again != url || revision != rev {
		return err
	}
	if dirty, err := isModified(); err != nil || !dirty {
		return err
	}
	now, err := os.Lstat(abs)
	if err != nil {
		return err
	}
	_, freshHash, err := intentFileHash(ctx, abs)
	if err != nil {
		return err
	}
	if !os.SameFile(info, now) || !now.ModTime().Equal(info.ModTime()) || freshHash != localHash {
		return nil
	}
	if localOnly {
		if s.RedetectFileModification != nil {
			s.RedetectFileModification(rel)
		}
		return nil
	}
	if err = os.Chmod(incoming, info.Mode().Perm()); err != nil {
		return err
	}
	dir := filepath.Join(wc, kolizjeDir)
	if err = os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if _, err = intentSafePath(wc, cacheEntry{Rel: kolizjeDir, Abs: dir}); err != nil {
		return err
	}
	folder, err := os.MkdirTemp(dir, "conflicted-copy-")
	if err != nil {
		return err
	}
	saved := filepath.Join(folder, filepath.Base(datedConflictName(rel, info.ModTime())))
	meta := conflictMeta{OrigRel: rel, SavedAs: filepath.Base(saved), Timestamp: time.Now().Format(time.RFC3339), Size: info.Size(), Type: "lokalne"}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err = os.WriteFile(saved+".meta", data, 0600); err != nil {
		return err
	}
	if err = ctx.Err(); err == nil {
		err = installOfflineVersion(abs, incoming, saved)
	}
	if err != nil {
		// ReplaceFile can report an error after preserving the original.
		// Never discard that file or its metadata on an ambiguous result.
		if _, statErr := os.Lstat(saved); errors.Is(statErr, os.ErrNotExist) {
			_ = os.Remove(saved + ".meta")
			_ = os.Remove(folder)
		}
		return err
	}
	savedRel := filepath.Join(kolizjeDir, filepath.Base(folder), filepath.Base(saved))
	s.ErrSink.Emit(errmap.Entry{Code: errmap.CodeReconFlict, Key: "recon.conflict", Severity: errmap.SevWarn, Hint: errmap.HintRequireAction, Msg: fmt.Sprintf("%s: preserved local copy in %s; installed server r%d", rel, savedRel, rev)})
	return s.verifyOfflineFileClean(ctx, wc, rel)
}

func (s *Service) verifyOfflineFileClean(ctx context.Context, wc, rel string) error {
	rows, err := s.Cli.Status(ctx, wc, []string{rel})
	if err != nil {
		return err
	}
	if len(rows) != 1 || filepath.ToSlash(rows[0].Path) != rel || rows[0].Item != "normal" || rows[0].Conflicted || (rows[0].Props != "normal" && rows[0].Props != "none") {
		return errors.New("SVN has not confirmed a clean working file after reconciliation")
	}
	return nil
}

func datedConflictName(rel string, mtime time.Time) string {
	ext := filepath.Ext(rel)
	return strings.TrimSuffix(rel, ext) + " (" + mtime.UTC().Format("2006-01-02 15-04-05 UTC") + ")" + ext
}
