package watcher

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

// WithReceivedDirectoriesMutation acknowledges only explicitly selected
// directory observations around a metadata-only SVN reconciliation. Files,
// siblings and later observations are never folded into this acknowledgement.
func (s *Scanner) WithReceivedDirectoriesMutation(ctx context.Context, paths []string, operation func() error) error {
	if operation == nil || len(paths) == 0 || len(paths) > 512 {
		return errors.New("invalid received directory reconciliation")
	}
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	s.mu.Lock()
	p := &PublicationSnapshot{Session: s.session, Sequence: s.sequence}
	s.mu.Unlock()
	before := make(map[string]os.FileInfo)
	seen := make(map[string]bool)
	for _, rel := range paths {
		if !publicationPath(rel) || seen[rel] {
			return errors.New("invalid received directory path")
		}
		seen[rel] = true
		info, err := os.Lstat(filepath.Join(s.wc, filepath.FromSlash(rel)))
		e := PublicationEntry{Path: rel}
		if err == nil {
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return errors.New("received directory acknowledgement refuses a file or link")
			}
			before[rel] = info
			e.Present, e.IsDir, e.Mtime = true, true, info.ModTime().Unix()
		} else if !os.IsNotExist(err) {
			return err
		}
		p.Entries = append(p.Entries, e)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := operation(); err != nil {
		return err
	}
	for _, rel := range paths {
		info, err := os.Lstat(filepath.Join(s.wc, filepath.FromSlash(rel)))
		old := before[rel]
		if old == nil {
			if !os.IsNotExist(err) {
				return errors.New("received directory appeared during reconciliation")
			}
		} else if err != nil || !os.SameFile(old, info) || old.Mode() != info.Mode() ||
			old.Size() != info.Size() || !old.ModTime().Equal(info.ModTime()) {
			return errors.New("received directory changed during reconciliation")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.acknowledgePublicationLocked(p)
}
