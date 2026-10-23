//go:build native_svn_probe

package commit

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filees/internal/svnurl"
	"filees/pkg/client"
	"filees/pkg/watcher"
)

// All product SVN operations use the native helper; CLI tools only create and
// independently inspect a disposable repository. A one-hour timer/size tier
// makes a missing continuation fail without waiting for a second normal tick.
func TestAutomaticBatchSeriesRealNativePublication(t *testing.T) {
	root := t.TempDir()
	repo, wc := filepath.Join(root, "repo"), filepath.Join(root, "wc")
	run := func(tool string, args ...string) string {
		t.Helper()
		b, err := exec.CommandContext(t.Context(), tool, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v %s", tool, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	run("svnadmin", "create", repo)
	// FSFS marks immutable files read-only. Restore write permission only in
	// this fixture before Go's TempDir cleanup removes it on Windows.
	t.Cleanup(func() {
		if err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				return os.Chmod(path, info.Mode()|0200)
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	})
	helper := os.Getenv("FILEES_SVN_PROBE")
	if !filepath.IsAbs(helper) {
		t.Fatal("FILEES_SVN_PROBE must identify the native helper")
	}
	url := svnurl.File(repo)
	cli := client.New(client.Options{Timeout: 20 * time.Second, NativeSVNPath: helper, SvnPath: filepath.Join(root, "absent-cli")})
	if _, err := cli.Checkout(t.Context(), url, wc); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"state", "commit_cache"} {
		if err := os.MkdirAll(filepath.Join(wc, ".filees", dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var held atomic.Bool
	s := &Service{Cli: cli, RepoURL: url, repoID: "native-series", wc: wc, RequireSVNMetadata: true, SyncHeld: held.Load,
		Rules: Rules{Window: time.Hour, NewLatency: time.Nanosecond, ModifiedQuiet: time.Nanosecond,
			MaxBatchFiles: 2, BacklogFlushBytes: 1, SizeTiers: []SizeTier{{Interval: time.Hour}}},
		staging: map[string]*stageItem{}, cachePath: filepath.Join(wc, ".filees", "commit_cache", "cache.json")}
	for i := range 5 {
		rel := fmt.Sprintf("photo-%02d.jpg", i)
		abs := filepath.Join(wc, rel)
		if err := os.WriteFile(abs, []byte("native series content "+rel), 0600); err != nil {
			t.Fatal(err)
		}
		s.staging[rel] = &stageItem{Rel: rel, Abs: abs, Op: watcher.Added, FirstSeen: time.Now().Add(-time.Hour), LastSeen: time.Now().Add(-time.Hour)}
	}
	if err := s.saveCacheChecked(); err != nil {
		t.Fatal(err)
	}
	events, published, done := make(chan watcher.Event, 1), make(chan struct{}, 8), make(chan struct{})
	s.OnBatchPublished = func() { published <- struct{}{} }
	ctx, cancel := context.WithCancel(t.Context())
	go func() { defer close(done); s.Run(ctx, "native-series", wc, events) }()
	defer func() {
		held.Store(true)
		close(events)
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("native series did not stop")
		}
	}()
	events <- watcher.Event{Path: filepath.Join(wc, "photo-00.jpg"), Rel: "photo-00.jpg", Op: watcher.Added, Type: watcher.EntryFile}
	deadline := time.After(30 * time.Second)
	for i := 0; i < 3; i++ {
		select {
		case <-published:
		case <-deadline:
			t.Fatal("native series did not publish all three batches without another tick")
		}
	}
	// Publication notification precedes final receipt retirement. Wait on the
	// operation mutex before checking the fully durable result.
	s.wcOpMu.Lock()
	pending, batches := s.stagingLen(), s.commitBatches.Load()
	s.wcOpMu.Unlock()
	if pending != 0 || batches != 3 || run("svnlook", "youngest", repo) != "3" {
		t.Fatalf("tail/receipt mismatch: pending=%d batches=%d", pending, batches)
	}
	for rev, count := range map[string]int{"1": 2, "2": 2, "3": 1} {
		if changed := strings.Split(run("svnlook", "changed", "-r", rev, repo), "\n"); len(changed) != count {
			t.Fatalf("revision %s: %q", rev, changed)
		}
	}
	for i := range 5 {
		rel := fmt.Sprintf("photo-%02d.jpg", i)
		if run("svnlook", "cat", repo, rel) != "native series content "+rel {
			t.Fatal("wrong committed content", rel)
		}
	}
}
