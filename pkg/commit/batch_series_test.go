package commit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filees/pkg/runtime"
	"filees/pkg/watcher"
)

type batchSeriesFixture struct {
	s         *Service
	cli       *stagingClient
	wc        string
	events    chan watcher.Event
	published chan int
	done      chan struct{}
	cancel    context.CancelFunc
	held      atomic.Bool
	onBatch   func(int)
	stopOnce  sync.Once
}

func newBatchSeriesFixture(t *testing.T, count int, tick time.Duration) *batchSeriesFixture {
	t.Helper()
	f := &batchSeriesFixture{wc: t.TempDir(), events: make(chan watcher.Event, 128), published: make(chan int, 64), done: make(chan struct{})}
	f.cli = &stagingClient{statuses: map[string]string{}, revision: 7}
	f.s = &Service{Cli: f.cli, wc: f.wc, repoID: "series", SyncHeld: f.held.Load,
		Rules: Rules{Window: tick, NewLatency: time.Hour, ModifiedQuiet: time.Nanosecond,
			ModifiedMaxWait: 24 * time.Hour, MaxBatchFiles: 2, BacklogFlushBytes: 1,
			SizeTiers: []SizeTier{{Interval: time.Hour}}},
		staging: map[string]*stageItem{}, cachePath: filepath.Join(f.wc, ".filees", "commit_cache", "cache.json")}
	for i := range count {
		rel := fmt.Sprintf("photo-%02d.jpg", i)
		abs := filepath.Join(f.wc, rel)
		if err := os.WriteFile(abs, []byte("photo"), 0600); err != nil {
			t.Fatal(err)
		}
		f.cli.statuses[rel] = "modified"
		f.s.staging[rel] = &stageItem{Rel: rel, Abs: abs, Op: watcher.Modified,
			FirstSeen: time.Now().Add(-2 * time.Hour), LastSeen: time.Now().Add(-2 * time.Hour)}
	}
	t.Cleanup(func() { f.stop(t) })
	return f
}

func (f *batchSeriesFixture) start(t *testing.T, wake bool) {
	t.Helper()
	if err := f.s.saveCacheChecked(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	f.cancel = cancel
	f.s.OnBatchPublished = func() {
		if f.onBatch != nil {
			f.onBatch(f.cli.commits)
		}
		f.published <- f.cli.commits
	}
	go func() { defer close(f.done); f.s.Run(ctx, "series", f.wc, f.events) }()
	if wake {
		f.events <- watcher.Event{Path: filepath.Join(f.wc, "photo-00.jpg"), Rel: "photo-00.jpg", Op: watcher.Modified, Type: watcher.EntryFile}
	}
}

func (f *batchSeriesFixture) stop(t *testing.T) {
	t.Helper()
	f.stopOnce.Do(func() {
		if f.cancel == nil {
			return
		}
		// Prevent the separate forced shutdown drain from hiding an ordinary
		// scheduler failure (or making a paused-series test publish on cleanup).
		f.held.Store(true)
		close(f.events)
		f.cancel()
		select {
		case <-f.done:
		case <-time.After(5 * time.Second):
			t.Error("series fixture did not stop")
		}
	})
}

func (f *batchSeriesFixture) waitPublished(t *testing.T, want int) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case got := <-f.published:
			if got == want {
				return
			}
		case <-deadline:
			t.Fatalf("series did not reach %d publications before another tick/interval", want)
		}
	}
}

func TestAutomaticBatchSeriesDoesNotWaitForTickOrSizeInterval(t *testing.T) {
	for _, highWater := range []bool{false, true} {
		t.Run(fmt.Sprint(highWater), func(t *testing.T) {
			tick := time.Hour
			if !highWater {
				tick = 10 * time.Millisecond
			}
			f := newBatchSeriesFixture(t, 5, tick)
			f.start(t, highWater)
			f.waitPublished(t, 3)
			f.stop(t)
			if f.cli.commits != 3 || f.s.stagingLen() != 0 {
				t.Fatal("series lost its tail")
			}
			for _, paths := range f.cli.commitBatches {
				if len(paths) > 2 {
					t.Fatalf("batch limit bypassed: %q", paths)
				}
			}
		})
	}
}

func TestAutomaticBatchSeriesStopsOnPauseOrFailure(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(fmt.Sprint(failure), func(t *testing.T) {
			f := newBatchSeriesFixture(t, 5, time.Hour)
			f.onBatch = func(n int) {
				if n == 1 {
					if failure {
						f.cli.commitErr = errors.New("injected second-batch refusal")
					} else {
						f.held.Store(true)
					}
				}
			}
			f.start(t, true)
			f.waitPublished(t, 1)
			time.Sleep(100 * time.Millisecond)
			f.stop(t)
			wantAttempts := 1
			if failure {
				wantAttempts = 2
			}
			if f.cli.commits != wantAttempts || f.s.stagingLen() != 3 {
				t.Fatalf("series retried failure/ignored hold: attempts=%d pending=%d", f.cli.commits, f.s.stagingLen())
			}
		})
	}
}

func TestAutomaticBatchSeriesHonorsByteLimit(t *testing.T) {
	f := newBatchSeriesFixture(t, 5, time.Hour)
	f.s.Rules.MaxBatchFiles, f.s.Rules.MaxBatchBytes = 100, 6
	if err := os.WriteFile(filepath.Join(f.wc, "photo-00.jpg"), make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	f.start(t, true)
	f.waitPublished(t, 5)
	f.stop(t)
	for _, paths := range f.cli.commitBatches {
		if len(paths) != 1 {
			t.Fatalf("byte limit bypassed, including oversized file: %q", paths)
		}
	}
}

func TestAutomaticBatchSeriesRepoPauseStopsAfterReceiptAndResumesTail(t *testing.T) {
	f := newBatchSeriesFixture(t, 5, 20*time.Millisecond)
	pause := &runtime.SyncPause{}
	f.s.Pause = pause
	f.onBatch = func(n int) {
		if n == 1 {
			if err := pause.SetRepo("series", true); err != nil {
				panic(err)
			}
		}
	}
	f.start(t, true)
	f.waitPublished(t, 1)
	// The first receipt is already saved, but the next batch must not enter.
	select {
	case <-f.published:
		t.Fatal("published another batch while paused")
	case <-time.After(120 * time.Millisecond):
	}
	if err := pause.SetRepo("series", false); err != nil {
		t.Fatal(err)
	}
	f.waitPublished(t, 3)
	f.stop(t)
	if f.cli.commits != 3 || f.s.stagingLen() != 0 {
		t.Fatal("resume lost tail", f.cli.commits, f.s.stagingLen())
	}
}

func TestAutomaticBatchReportsPauseAtAdmissionWithoutDiscardingQueue(t *testing.T) {
	f := newBatchSeriesFixture(t, 3, time.Hour)
	f.s.Pause = &runtime.SyncPause{}
	if err := f.s.Pause.SetRepo("series", true); err != nil {
		t.Fatal(err)
	}
	if more, err := f.s.tryAutomaticBatch(t.Context(), f.wc, true); more || !errors.Is(err, runtime.ErrSyncPaused) {
		t.Fatal(more, err)
	}
	if f.cli.commits != 0 || f.s.stagingLen() != 3 {
		t.Fatal("paused admission changed queue")
	}
}

func TestAutomaticBatchSeriesDoesNotForceImmatureAddition(t *testing.T) {
	f := newBatchSeriesFixture(t, 5, time.Hour)
	rel := "young.jpg"
	abs := filepath.Join(f.wc, rel)
	if err := os.WriteFile(abs, []byte("young"), 0600); err != nil {
		t.Fatal(err)
	}
	f.cli.statuses[rel] = "unversioned"
	f.s.staging[rel] = &stageItem{Rel: rel, Abs: abs, Op: watcher.Added, FirstSeen: time.Now(), LastSeen: time.Now()}
	f.start(t, true)
	f.waitPublished(t, 3)
	f.stop(t)
	if f.s.stagingLen() != 1 || f.s.staging[rel] == nil {
		t.Fatal("addition latency bypassed")
	}
	for _, paths := range f.cli.commitBatches {
		for _, path := range paths {
			if path == rel {
				t.Fatal("immature addition published")
			}
		}
	}
}

func TestAutomaticBatchSeriesAcceptsFreshEventBeforeNextBatch(t *testing.T) {
	f := newBatchSeriesFixture(t, 4, 10*time.Millisecond)
	f.s.Rules.MaxBatchFiles, f.s.Rules.ModifiedQuiet, f.s.Rules.BacklogFlushBytes = 1, time.Hour, 1<<30
	f.onBatch = func(n int) {
		if n == 1 {
			f.events <- watcher.Event{Path: filepath.Join(f.wc, "photo-01.jpg"), Rel: "photo-01.jpg", Type: watcher.EntryFile, Op: watcher.Modified}
		}
	}
	f.start(t, false)
	f.waitPublished(t, 3)
	f.stop(t)
	if f.s.stagingLen() != 1 || f.s.staging["photo-01.jpg"] == nil {
		t.Fatal("fresh edit did not retain its quiet period")
	}
	for _, paths := range f.cli.commitBatches {
		for _, path := range paths {
			if path == "photo-01.jpg" {
				t.Fatal("fresh edit published by continuation")
			}
		}
	}
}

func TestAutomaticBatchSeriesIngestsMoreThanOneEventChunk(t *testing.T) {
	f := newBatchSeriesFixture(t, 5, 10*time.Millisecond)
	f.s.Rules.MaxBatchFiles, f.s.Rules.ModifiedQuiet, f.s.Rules.BacklogFlushBytes = 1, time.Hour, 1<<30
	f.onBatch = func(n int) {
		if n != 1 {
			return
		}
		for range 64 {
			f.events <- watcher.Event{Path: filepath.Join(f.wc, "photo-02.jpg"), Rel: "photo-02.jpg", Type: watcher.EntryFile, Op: watcher.Modified}
		}
		f.events <- watcher.Event{Path: filepath.Join(f.wc, "photo-01.jpg"), Rel: "photo-01.jpg", Type: watcher.EntryFile, Op: watcher.Modified}
	}
	f.start(t, false)
	f.waitPublished(t, 3)
	f.stop(t)
	if f.s.stagingLen() != 2 || f.s.staging["photo-01.jpg"] == nil || f.s.staging["photo-02.jpg"] == nil {
		t.Fatal("continuation selected files before ingesting the event backlog")
	}
	for _, paths := range f.cli.commitBatches {
		for _, path := range paths {
			if path == "photo-01.jpg" || path == "photo-02.jpg" {
				t.Fatal("fresh edit published before ingesting the event backlog")
			}
		}
	}
}

type nullBatchSeriesClient struct{ *stagingClient }

func (c *nullBatchSeriesClient) CommitWithRevision(ctx context.Context, wc, _ string, paths []string, message string, _ bool) (string, int64, error) {
	out, err := c.Commit(ctx, wc, paths, message)
	return out, 0, err
}

func TestAutomaticBatchSeriesDoesNotSpinOnNoPublication(t *testing.T) {
	f := newBatchSeriesFixture(t, 5, time.Hour)
	f.cli.commitCh = make(chan struct{}, 64)
	f.s.Cli = &nullBatchSeriesClient{f.cli}
	f.start(t, true)
	select {
	case <-f.cli.commitCh:
	case <-time.After(3 * time.Second):
		t.Fatal("first attempt did not start")
	}
	time.Sleep(100 * time.Millisecond)
	f.stop(t)
	if f.cli.commits != 1 || f.s.commitBatches.Load() != 0 || f.s.stagingLen() != 5 {
		t.Fatalf("null receipt caused busy retry/lost queue: attempts=%d pending=%d", f.cli.commits, f.s.stagingLen())
	}
}

func TestAutomaticBatchSeriesStopsOnOfflineAndRecovery(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprint(recovery), func(t *testing.T) {
			f := newBatchSeriesFixture(t, 5, time.Hour)
			f.onBatch = func(n int) {
				if n == 1 {
					if recovery {
						f.s.workingRecoveryRequired.Store(true)
					} else {
						f.s.goOffline(errors.New("injected transport outage"))
					}
				}
			}
			f.start(t, true)
			f.waitPublished(t, 1)
			time.Sleep(100 * time.Millisecond)
			f.stop(t)
			if f.cli.commits != 1 || f.s.stagingLen() != 3 {
				t.Fatal("continuation bypassed offline/recovery gate")
			}
		})
	}
}

func TestAutomaticBatchSeriesStopsOnManualPauseCancellationAndCacheFailure(t *testing.T) {
	for _, reason := range []string{"manual", "cancel", "cache"} {
		t.Run(reason, func(t *testing.T) {
			f := newBatchSeriesFixture(t, 5, time.Hour)
			f.s.Pause = &runtime.SyncPause{}
			f.onBatch = func(n int) {
				if n != 1 {
					return
				}
				switch reason {
				case "manual":
					f.s.Pause.SetManual(true)
				case "cancel":
					// Hold the separate shutdown drain, not the cancelled attempt.
					f.held.Store(true)
					f.cancel()
				case "cache":
					// A regular file cannot be a cache parent, on either platform.
					f.s.cachePath = filepath.Join(f.wc, "photo-04.jpg", "cache.json")
				}
			}
			f.start(t, true)
			f.waitPublished(t, 1)
			time.Sleep(100 * time.Millisecond)
			f.stop(t)
			if f.cli.commits != 1 || f.s.stagingLen() != 3 {
				t.Fatalf("%s bypassed: attempts=%d pending=%d", reason, f.cli.commits, f.s.stagingLen())
			}
		})
	}
}
