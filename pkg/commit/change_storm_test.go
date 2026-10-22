package commit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"filees/pkg/runtime"
	"filees/pkg/watcher"
)

func TestStormBlocksAutomaticForcedAndPollBeforeNewSVNWork(t *testing.T) {
	wc := t.TempDir()
	s := Service{SyncHeld: func() bool { return true }} // nil client must not be touched
	if err := s.tryCommitMode(t.Context(), wc, false); err != nil {
		t.Fatal(err)
	}
	if err := s.tryCommitLocked(t.Context(), wc, true); !errors.Is(err, runtime.ErrSyncPaused) {
		t.Fatal(err)
	}
	s.pollOnce(t.Context(), wc, filepath.Join(wc, "head.rev"))
	// This fence does not weaken an existing local recovery refusal.
	s.workingRecoveryRequired.Store(true)
	if err := s.tryCommitLocked(t.Context(), wc, true); !errors.Is(err, ErrWorkingCopyRecoveryPending) {
		t.Fatal(err)
	}
}

type stormBlockingClient struct {
	*stagingClient
	entered, release chan struct{}
}

func (c *stormBlockingClient) Commit(ctx context.Context, wc string, paths []string, message string) (string, error) {
	close(c.entered)
	select {
	case <-c.release:
		return c.stagingClient.Commit(ctx, wc, paths, message)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestStormDoesNotCancelAnAlreadyStartedCommit(t *testing.T) {
	wc := t.TempDir()
	path := filepath.Join(wc, "photo.jpg")
	if err := os.WriteFile(path, []byte("photo"), 0600); err != nil {
		t.Fatal(err)
	}
	var held atomic.Bool
	c := &stormBlockingClient{stagingClient: &stagingClient{statuses: map[string]string{"photo.jpg": "unversioned"}, revision: 7, commitOut: "Committed revision 7."}, entered: make(chan struct{}), release: make(chan struct{})}
	s := Service{Cli: c, SyncHeld: held.Load, Rules: Rules{NewLatency: time.Nanosecond, MaxBatchFiles: 10}, wc: wc,
		staging: make(map[string]*stageItem), cachePath: filepath.Join(wc, ".filees", "commit_cache", "cache.json")}
	s.acceptEvent(watcher.Event{Path: path, Rel: "photo.jpg", Type: watcher.EntryFile, Op: watcher.Added})
	done := make(chan error, 1)
	go func() { done <- s.tryCommitMode(t.Context(), wc, true) }()
	select {
	case <-c.entered:
	case err := <-done:
		t.Fatalf("commit ended before transport: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("commit did not start")
	}
	held.Store(true)
	close(c.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c.commits != 1 || s.stagingLen() != 0 {
		t.Fatal("started commit was interrupted or its receipt lost")
	}
}

func TestStormAcceptsEventsOnlyAfterDurableCacheIncludingEarlierFailures(t *testing.T) {
	wc := t.TempDir()
	badParent := filepath.Join(wc, "not-a-directory")
	if err := os.WriteFile(badParent, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	accepted := 0
	s := Service{Cli: &stagingClient{}, wc: wc, cachePath: filepath.Join(badParent, "cache.json"),
		staging: make(map[string]*stageItem), OnEventsAccepted: func(n int) { accepted += n }}
	for i, rel := range []string{"one.jpg", "two.jpg"} {
		path := filepath.Join(wc, rel)
		if err := os.WriteFile(path, []byte("photo"), 0600); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			s.cachePath = filepath.Join(wc, ".filees", "commit_cache", "cache.json")
		}
		s.acceptEvent(watcher.Event{Path: path, Rel: rel, Type: watcher.EntryFile, Op: watcher.Added})
		if i == 0 && accepted != 0 {
			t.Fatal("failed save acknowledged delivery")
		}
	}
	if accepted != 2 {
		t.Fatalf("accepted=%d, want both durably saved events", accepted)
	}
	restored := Service{wc: wc, cachePath: s.cachePath, staging: make(map[string]*stageItem)}
	restored.loadCache()
	if len(restored.staging) != 2 {
		t.Fatal("events lost from durable queue")
	}
}

func TestStormScannerToDurableQueueSurvivesShutdownWithoutPublishing(t *testing.T) {
	wc := t.TempDir()
	state := filepath.Join(wc, ".filees", "state")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(state, "manifest.json")
	if err := os.WriteFile(manifest, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 512; i++ {
		if err := os.WriteFile(filepath.Join(wc, fmt.Sprintf("photo-%04d.jpg", i)), []byte("photo"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	scanner, err := watcher.NewScanner(watcher.Options{WC: wc, StatePath: manifest, ScanPeriod: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int64
	c := &stagingClient{}
	s := Service{Cli: c, SyncHeld: scanner.ChangeStormPaused, OnQueueRestored: scanner.RestoreStormBacklog,
		OnEventsAccepted: func(n int) { scanner.AcceptStormEvents(n); accepted.Add(int64(n)) },
		Rules:            Rules{Window: 10 * time.Millisecond, NewLatency: time.Nanosecond, BacklogFlushBytes: 1}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := scanner.Start(ctx)
	done := make(chan struct{})
	go func() { s.Run(ctx, "photos", wc, events); close(done) }()
	deadline := time.After(5 * time.Second)
	for accepted.Load() < 512 {
		select {
		case <-deadline:
			t.Fatal("watcher observations did not reach durable cache")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("controlled shutdown stalled")
	}
	if c.adds != 0 || c.commits != 0 {
		t.Fatal("storm/shutdown published an incomplete tree")
	}
	restored := Service{wc: wc, cachePath: filepath.Join(wc, ".filees", "commit_cache", "cache.json"), staging: make(map[string]*stageItem)}
	restored.loadCache()
	if len(restored.staging) != 512 || !scanner.ChangeStormPaused() {
		t.Fatal("queue or hold lost at shutdown")
	}
}
