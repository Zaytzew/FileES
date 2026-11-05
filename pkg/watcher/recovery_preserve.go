package watcher

import (
	"context"
	"errors"
)

// Explicit, independently backed preservation under the WC writer. The
// recovery fence already stops scans, including after a process restart.
// A confirmed move acknowledges ONLY these files as absent from this point;
// it never publishes deletion, resets an unrelated baseline, or opens bytes.
func (s *Scanner) WithPreservedFilesMutation(ctx context.Context, paths []string, operation func() error) error {
	if operation == nil || len(paths) == 0 || len(paths) > 256 {
		return errors.New("invalid recovery preservation")
	}
	seen := map[string]bool{}
	for _, path := range paths {
		if !publicationPath(path) || seen[path] {
			return errors.New("invalid preserved file selection")
		}
		seen[path] = true
	}
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	p := &PublicationSnapshot{Session: s.session, Sequence: s.sequence}
	for _, path := range paths {
		if s.cur[path].IsDir {
			s.mu.Unlock()
			return errors.New("preservation refuses directory acknowledgement")
		}
		p.Entries = append(p.Entries, PublicationEntry{Path: path})
	}
	s.mu.Unlock()
	if err := operation(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.acknowledgePublicationLocked(p)
}
