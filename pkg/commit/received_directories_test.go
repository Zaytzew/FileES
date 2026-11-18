package commit

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filees/pkg/client"
	"filees/pkg/errcat"
	"filees/pkg/errmap"
	"filees/pkg/watcher"
)

type receivedDirectoryClient struct {
	client.Client
	reconciled      bool
	calls           int
	failAfterEffect bool
}

func (c *receivedDirectoryClient) Status(_ context.Context, _ string, paths []string) ([]client.StatusEntry, error) {
	var out []client.StatusEntry
	for _, p := range paths {
		e := client.StatusEntry{Path: p, Props: "none", Item: "none"}
		if p == "old" {
			if c.reconciled {
				e.Item = "unversioned"
			} else {
				e.Item = "added"
				e.Conflicted = true
			}
		} else if p == "old/nested" && !c.reconciled {
			e.Item = "missing"
		}
		out = append(out, e)
	}
	return out, nil
}
func (c *receivedDirectoryClient) ReconcileEmptyIncomingDirectory(_ context.Context, _ string, _ string, rel string, revision int64) error {
	if rel != "old" || revision != 3 {
		return errors.New("wrong selection")
	}
	c.calls++
	c.reconciled = true
	if c.failAfterEffect {
		return errors.New("lost native ACK")
	}
	return nil
}
func receivedDirectoryService(t *testing.T) (*Service, *receivedDirectoryClient) {
	t.Helper()
	wc := t.TempDir()
	for _, p := range []string{".filees/state", ".filees/commit_cache", "old"} {
		if err := os.MkdirAll(filepath.Join(wc, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	c := &receivedDirectoryClient{}
	now := time.Now().Add(-time.Minute)
	s := &Service{Anchor: true, Cli: c, RepoURL: "svn://host/repo", wc: wc, cachePath: filepath.Join(wc, ".filees/commit_cache/cache.json"), staging: map[string]*stageItem{}}
	for _, p := range []string{"old", "old/nested", "other.txt"} {
		op := watcher.Added
		if p == "old/nested" {
			op = watcher.Deleted
		}
		s.staging[p] = &stageItem{Rel: p, Abs: filepath.Join(wc, filepath.FromSlash(p)), IsDir: p != "other.txt", Op: op, FirstSeen: now, LastSeen: now, ver: 1}
	}
	s.AnchorProjection = func(operation func(AnchorProjectionSnapshot) error) error {
		return operation(AnchorProjectionSnapshot{Revision: 3, Nodes: map[string]string{"kept": "dir"}})
	}
	s.FenceReceivedDirectories = func(ctx context.Context, paths []string, operation func() error) error { return operation() }
	return s, c
}

func TestReceivedDirectoriesPreserveFilesAndReplayLostACK(t *testing.T) {
	s, c := receivedDirectoryService(t)
	c.failAfterEffect = true
	if err := s.reconcileReceivedDirectories(t.Context(), s.wc); err == nil {
		t.Fatal("lost ACK accepted")
	}
	if len(s.staging) != 3 || !hasReceivedDirectoryIntent(s.wc) || !HasPendingWorkingCopyRecovery(s.wc) {
		t.Fatal("uncertain work not retained")
	}
	if c.calls != 1 {
		t.Fatal(c.calls)
	}
	// Startup cannot retire the ACK before the durable queue has been loaded.
	cache := s.cachePath
	s.cachePath = ""
	if err := s.reconcileReceivedDirectories(t.Context(), s.wc); !errors.Is(err, ErrWorkingCopyRecoveryPending) {
		t.Fatal(err)
	}
	s.cachePath = cache
	c.failAfterEffect = false
	if err := s.reconcileReceivedDirectories(t.Context(), s.wc); err != nil {
		t.Fatal(err)
	}
	if c.calls != 1 || hasReceivedDirectoryIntent(s.wc) || len(s.staging) != 1 || s.staging["other.txt"] == nil {
		t.Fatal("replay lost other work", c.calls, s.staging)
	}
	if !HasPendingWorkingCopyRecovery(s.wc) {
		t.Fatal("ordinary recovery was bypassed")
	}
}

func TestTreeWaitRetainsQueueAndDoesNotSetPublicationHold(t *testing.T) {
	s, cli := receivedDirectoryService(t)
	var journal bytes.Buffer
	s.ErrSink = errmap.NewSink(&journal, "fixture")
	var held []bool
	s.OnPublicationHeld = func(v bool) { held = append(held, v) }
	wait := errcat.New(errcat.KeyAnchorTreeWaiting, nil, nil)
	projection := s.AnchorProjection
	s.AnchorProjection = func(func(AnchorProjectionSnapshot) error) error { return wait }
	for range 3 {
		err := s.reconcileReceivedDirectories(t.Context(), s.wc)
		if err == nil {
			t.Fatal("missing canonical map did not block reconciliation")
		}
		s.recordCommitFailure("try", err)
	}
	if len(s.staging) != 3 || cli.calls != 0 || hasReceivedDirectoryIntent(s.wc) {
		t.Fatalf("wait consumed queued work or reached SVN: %v %d", s.staging, cli.calls)
	}
	if len(held) != 0 || bytes.Count(journal.Bytes(), []byte("\n")) != 1 ||
		!bytes.Contains(journal.Bytes(), []byte(`"severity":"INFO"`)) {
		t.Fatalf("wait became failure or repeated: %v %s", held, journal.String())
	}
	broken := errors.New("persist publication queue: disk full")
	s.recordCommitFailure("try", errors.Join(wait, broken))
	s.recordCommitFailure("try", errors.Join(broken, wait))
	s.recordCommitFailure("try", wait)
	if len(held) != 1 || !held[0] || bytes.Count(journal.Bytes(), []byte("disk full")) == 0 {
		t.Fatalf("wait hid/cleared a real failure: %v %s", held, journal.String())
	}
	s.AnchorProjection = projection
	if err := s.reconcileReceivedDirectories(t.Context(), s.wc); err != nil || cli.calls != 1 ||
		len(s.staging) != 1 || s.staging["other.txt"] == nil {
		t.Fatalf("updated map did not resume safely: %v %d %v", err, cli.calls, s.staging)
	}
}

func TestReceivedDirectoriesDoNotEraseNewerOrNestedLocalWork(t *testing.T) {
	t.Run("replaced-after-lost-ACK", func(t *testing.T) {
		s, c := receivedDirectoryService(t)
		c.failAfterEffect = true
		if err := s.reconcileReceivedDirectories(t.Context(), s.wc); err == nil {
			t.Fatal("lost ACK accepted")
		}
		if err := os.Rename(filepath.Join(s.wc, "old"), filepath.Join(s.wc, "saved-old")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(s.wc, "old"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := s.reconcileReceivedDirectories(t.Context(), s.wc); err == nil || c.calls != 1 || len(s.staging) != 3 || !hasReceivedDirectoryIntent(s.wc) {
			t.Fatal("replacement was acknowledged", err, c.calls, s.staging)
		}
	})
	t.Run("nested-file", func(t *testing.T) {
		s, c := receivedDirectoryService(t)
		s.staging["old/new.txt"] = &stageItem{Rel: "old/new.txt", Op: watcher.Added}
		if err := s.reconcileReceivedDirectories(t.Context(), s.wc); err == nil || c.calls != 0 || len(s.staging) != 4 {
			t.Fatal(err, c.calls, s.staging)
		}
	})
	t.Run("newer-event", func(t *testing.T) {
		s, c := receivedDirectoryService(t)
		c.failAfterEffect = true
		if err := s.reconcileReceivedDirectories(t.Context(), s.wc); err == nil {
			t.Fatal("lost ACK accepted")
		}
		s.staging["old"].LastSeen = time.Now()
		s.staging["old"].ver++
		if err := s.reconcileReceivedDirectories(t.Context(), s.wc); err != nil {
			t.Fatal(err)
		}
		if s.staging["old"] == nil || s.staging["other.txt"] == nil {
			t.Fatal("newer event erased")
		}
	})
	t.Run("unknown-tree", func(t *testing.T) {
		s, c := receivedDirectoryService(t)
		s.AnchorProjection = func(func(AnchorProjectionSnapshot) error) error { return errors.New("not observed") }
		if err := s.reconcileReceivedDirectories(t.Context(), s.wc); err == nil || c.calls != 0 || len(s.staging) != 3 {
			t.Fatal(err, c.calls)
		}
	})
	t.Run("remote-still-present", func(t *testing.T) {
		s, c := receivedDirectoryService(t)
		s.AnchorProjection = func(f func(AnchorProjectionSnapshot) error) error {
			return f(AnchorProjectionSnapshot{Revision: 3, Nodes: map[string]string{"old": "dir", "old/nested": "dir"}})
		}
		if err := s.reconcileReceivedDirectories(t.Context(), s.wc); err != nil || c.calls != 0 || len(s.staging) != 3 {
			t.Fatal(err, c.calls)
		}
	})
}
