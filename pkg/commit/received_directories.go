package commit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"filees/pkg/client"
	"filees/pkg/cloudfiles"
	"filees/pkg/watcher"
)

// AnchorProjectionSnapshot is a complete, persisted server tree bound by the
// daemon to this attachment and the open physical root. No guessed HEAD.
type AnchorProjectionSnapshot struct {
	Revision int64
	Nodes    map[string]string
}

const receivedDirectoriesName = "received-directories.pending.json"

type receivedDirectoryIntent struct {
	Schema, WC, URL, Root string
	RootIdentity          string
	Revision              int64
	Entries               []receivedDirectoryEntry
}
type receivedDirectoryEntry struct {
	Rel                 string
	Op                  watcher.OpType
	FirstSeen, LastSeen time.Time
}

func receivedDirectoriesPath(wc string) string {
	return filepath.Join(wc, ".filees", "state", receivedDirectoriesName)
}
func hasReceivedDirectoryIntent(wc string) bool {
	_, err := os.Lstat(receivedDirectoriesPath(wc))
	return !errors.Is(err, os.ErrNotExist)
}

// Caller holds admission and wcOpMu. Classification precedes new-file latency,
// sparse adoption and per-directory update; a failed view cannot authorize an ACK.
func (s *Service) reconcileReceivedDirectories(ctx context.Context, wc string) error {
	for i := 0; i < 512; i++ {
		s.mu.Lock()
		before := len(s.staging)
		s.mu.Unlock()
		if err := s.reconcileReceivedDirectoriesOnce(ctx, wc); err != nil {
			return err
		}
		s.mu.Lock()
		after := len(s.staging)
		s.mu.Unlock()
		if after >= before {
			return nil
		}
	}
	return errors.New("received directory reconciliation exceeded its bounded turn")
}

func (s *Service) reconcileReceivedDirectoriesOnce(ctx context.Context, wc string) error {
	if hasReceivedDirectoryIntent(wc) && s.cachePath == "" {
		return ErrWorkingCopyRecoveryPending // Startup must restore the durable queue before retiring its ACK.
	}
	if !s.Anchor || s.AnchorProjection == nil {
		if hasReceivedDirectoryIntent(wc) {
			return ErrWorkingCopyRecoveryPending
		}
		return nil
	}
	if HasUnresolvedCommit(wc) || HasPendingLocalTransaction(wc) {
		return ErrWorkingCopyRecoveryPending
	}
	var saved *receivedDirectoryIntent
	if raw, err := readReceivedDirectoryIntent(wc); err == nil {
		var in receivedDirectoryIntent
		if json.Unmarshal(raw, &in) != nil || in.Schema != "filees.received-directories/v1" || in.WC != wc || in.URL != s.RepoURL ||
			!safeIntentPath(in.Root) || in.RootIdentity == "" || in.Revision < 1 || len(in.Entries) == 0 || len(in.Entries) > 512 {
			return errors.New("invalid received directory recovery intent")
		}
		seen, rootSeen := map[string]bool{}, false
		for _, e := range in.Entries {
			if !safeIntentPath(e.Rel) || e.Rel != in.Root && !strings.HasPrefix(e.Rel, in.Root+"/") ||
				(e.Op != watcher.Added && e.Op != watcher.Deleted) || seen[e.Rel] {
				return errors.New("invalid received directory recovery selection")
			}
			seen[e.Rel] = true
			rootSeen = rootSeen || e.Rel == in.Root
		}
		if !rootSeen {
			return errors.New("received directory root is not selected")
		}
		saved = &in
	} else if !os.IsNotExist(err) {
		return err
	}
	s.mu.Lock()
	var pending []pendingEntry
	for _, it := range s.staging {
		if it.IsDir && (it.Op == watcher.Added || it.Op == watcher.Deleted) {
			pending = append(pending, pendingEntry{it, it.ver})
		}
	}
	s.mu.Unlock()
	if len(pending) == 0 && saved == nil {
		return nil
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].item.Rel < pending[j].item.Rel })
	return s.AnchorProjection(func(view AnchorProjectionSnapshot) error {
		if view.Revision < 0 || view.Nodes == nil {
			return errors.New("received directory baseline unavailable")
		}
		if saved != nil {
			if view.Revision < saved.Revision || view.Nodes[saved.Root] != "" {
				return errors.New("received directory remote baseline changed")
			}
			return s.finishReceivedDirectory(ctx, wc, *saved, view.Revision)
		}
		paths := make([]string, 0, len(pending))
		for _, pe := range pending {
			paths = append(paths, pe.item.Rel)
		}
		status, err := s.Cli.Status(ctx, wc, paths)
		if err != nil {
			return err
		}
		entries := make(map[string]client.StatusEntry)
		for _, e := range status {
			entries[filepath.ToSlash(e.Path)] = e
		}
		for _, pe := range pending {
			it := pe.item
			e, known := entries[it.Rel]
			if !known || e.Conflicted && e.Item != "added" || e.Props != "normal" && e.Props != "none" {
				continue
			}
			info, statErr := os.Lstat(filepath.Join(wc, filepath.FromSlash(it.Rel)))
			if it.Op == watcher.Added && view.Nodes[it.Rel] == "dir" && statErr == nil && info.IsDir() &&
				cloudfiles.IsPlaceholder(it.Abs) && !e.Conflicted &&
				(e.Item == "none" || e.Item == "unversioned" || e.Item == "normal") {
				s.removeReceivedDirectory(pe)
				continue
			}
			if view.Nodes[it.Rel] != "" {
				continue
			} // A genuine local deletion must still publish.
			if it.Op == watcher.Deleted && os.IsNotExist(statErr) && !e.Conflicted && (e.Item == "none" || e.Item == "unversioned") {
				s.removeReceivedDirectory(pe)
				continue
			}
			if e.Item != "missing" && e.Item != "normal" && !(e.Item == "added" && e.Conflicted) {
				continue
			}
			if view.Revision == 0 {
				return errors.New("versioned directory has no matching remote baseline")
			}
			if statErr != nil && !os.IsNotExist(statErr) {
				return statErr
			}
			if statErr == nil && !info.IsDir() {
				continue
			}
			in := receivedDirectoryIntent{Schema: "filees.received-directories/v1", WC: wc, URL: s.RepoURL, Root: it.Rel, Revision: view.Revision}
			in.RootIdentity, err = receivedDirectoryIdentity(filepath.Join(wc, filepath.FromSlash(it.Rel)), "", nil)
			if err != nil {
				return err
			}
			s.mu.Lock()
			for _, cur := range s.staging {
				if cur.Rel != it.Rel && !strings.HasPrefix(cur.Rel, it.Rel+"/") {
					continue
				}
				if !cur.IsDir || cur.OldRel != "" || cur.MoveScheduled || cur.RenameVerified ||
					(cur.Op != watcher.Added && cur.Op != watcher.Deleted) {
					s.mu.Unlock()
					return errors.New("received directory contains pending local work")
				}
				in.Entries = append(in.Entries, receivedDirectoryEntry{cur.Rel, cur.Op, cur.FirstSeen, cur.LastSeen})
			}
			s.mu.Unlock()
			if len(in.Entries) == 0 || len(in.Entries) > 512 {
				return errors.New("received directory selection exceeds bound")
			}
			if s.FenceReceivedDirectories == nil {
				return errors.New("received directory scanner fence unavailable")
			}
			if s.cachePath == "" {
				return errors.New("received directory reconciliation requires a durable queue")
			}
			if err := s.setWorkingCopyRecovery(wc, "running", nil); err != nil {
				return err
			}
			raw, err := json.Marshal(in)
			if err != nil {
				return err
			}
			if len(raw) > 1<<20 {
				return errors.New("received directory intent exceeds bound")
			}
			if err := atomicWriteStringInExistingDir(receivedDirectoriesPath(wc), string(raw)); err != nil {
				return err
			}
			return s.finishReceivedDirectory(ctx, wc, in, view.Revision)
		}
		return s.saveCacheChecked()
	})
}

func (s *Service) removeReceivedDirectory(pe pendingEntry) {
	s.mu.Lock()
	cur := s.staging[pe.item.Rel]
	removed := cur == pe.item && cur.ver == pe.ver
	if removed {
		delete(s.staging, pe.item.Rel)
	}
	s.mu.Unlock()
	if removed {
		s.recordReconciled(pe.item.Rel, pe.item.Op)
	}
}

func (s *Service) finishReceivedDirectory(ctx context.Context, wc string, in receivedDirectoryIntent, revision int64) error {
	if s.FenceReceivedDirectories == nil {
		return errors.New("received directory scanner fence unavailable")
	}
	paths := make([]string, 0, len(in.Entries))
	for _, e := range in.Entries {
		paths = append(paths, e.Rel)
	}
	if err := s.requireIdleCommitWriter(ctx, wc); err != nil {
		return err
	}
	if err := s.FenceReceivedDirectories(ctx, paths, func() error {
		_, err := receivedDirectoryIdentity(filepath.Join(wc, filepath.FromSlash(in.Root)), in.RootIdentity, func() error {
			status, err := s.Cli.Status(ctx, wc, []string{in.Root})
			if err != nil || len(status) != 1 {
				return errors.Join(err, errors.New("received directory status unavailable"))
			}
			if e := status[0]; !e.Conflicted && (e.Item == "none" || e.Item == "unversioned") {
				// A lost local ACK is replayed only under its immutable, bound intent.
				if info, err := os.Lstat(filepath.Join(wc, filepath.FromSlash(in.Root))); err == nil {
					if !info.IsDir() {
						return errors.New("received directory replaced by file")
					}
					children, err := os.ReadDir(filepath.Join(wc, filepath.FromSlash(in.Root)))
					if err != nil || len(children) != 0 {
						return errors.Join(err, errors.New("received directory acquired local entries"))
					}
				} else if !os.IsNotExist(err) {
					return err
				}
				return nil
			}
			c, ok := s.Cli.(interface {
				ReconcileEmptyIncomingDirectory(context.Context, string, string, string, int64) error
			})
			if !ok {
				return errors.New("received directory native reconciliation unavailable")
			}
			return c.ReconcileEmptyIncomingDirectory(ctx, wc, s.RepoURL, in.Root, revision)
		})
		return err
	}); err != nil {
		return fmt.Errorf("received directory %s: %w", in.Root, err)
	}
	s.mu.Lock()
	var removed []receivedDirectoryEntry
	for _, e := range in.Entries {
		if cur := s.staging[e.Rel]; cur != nil && cur.IsDir && cur.OldRel == "" &&
			cur.Op == e.Op && cur.FirstSeen.Equal(e.FirstSeen) && cur.LastSeen.Equal(e.LastSeen) {
			delete(s.staging, e.Rel)
			removed = append(removed, e)
		}
	}
	s.mu.Unlock()
	if err := s.saveCacheChecked(); err != nil {
		return err
	}
	for _, e := range removed {
		s.recordReconciled(e.Rel, e.Op)
	}
	return os.Remove(receivedDirectoriesPath(wc))
}

// Retain the open object throughout the native operation. A replay may only
// acknowledge the same object (or the same absence), never a new empty directory
// created at the old path after a crash. Windows opens without delete sharing.
func receivedDirectoryIdentity(path, expected string, operation func() error) (string, error) {
	before, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if expected != "" && expected != "absent" {
			return "", errors.New("received directory disappeared since intent")
		}
		if operation != nil {
			if err := operation(); err != nil {
				return "", err
			}
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return "", errors.New("received directory appeared since intent")
		}
		return "absent", nil
	}
	if err != nil {
		return "", err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("received directory is not an ordinary directory")
	}
	f, err := openReceivedDirectory(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return "", errors.New("received directory changed while opening")
	}
	id, err := receivedDirectoryFileID(f)
	if err != nil {
		return "", err
	}
	if expected != "" && id != expected {
		return "", errors.New("received directory replaced since intent")
	}
	if operation != nil {
		if err := operation(); err != nil {
			return "", err
		}
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(opened, after) {
		return "", errors.New("received directory changed during reconciliation")
	}
	return id, nil
}

func readReceivedDirectoryIntent(wc string) ([]byte, error) {
	name := receivedDirectoriesPath(wc)
	before, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Size() > 1<<20 {
		return nil, errors.New("unsafe received directory intent")
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return nil, errors.Join(err, errors.New("received directory intent changed"))
	}
	return io.ReadAll(io.LimitReader(f, (1<<20)+1))
}
