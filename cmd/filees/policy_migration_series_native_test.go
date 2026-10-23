package main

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
	"filees/pkg/commit"
	"filees/pkg/config"
	"filees/pkg/talk"
	"filees/pkg/watcher"
)

func TestDeferredPolicyMigrationWithRealNativeBatchSeries(t *testing.T) {
	helper := os.Getenv("FILEES_SVN_PROBE")
	if !filepath.IsAbs(helper) {
		t.Skip("FILEES_SVN_PROBE required")
	}
	root := t.TempDir()
	// FSFS immutable files need write permission for Windows fixture cleanup.
	t.Cleanup(func() {
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() {
				return os.Chmod(path, info.Mode()|0200)
			}
			return err
		})
	})
	run := func(tool string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), tool, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v %s", tool, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	repository, wc := filepath.Join(root, "repo"), filepath.Join(root, "wc")
	run("svnadmin", "create", repository)
	url := svnurl.File(repository)
	cli := client.New(client.Options{NativeSVNPath: helper, SvnPath: filepath.Join(root, "absent-cli"), Timeout: 20 * time.Second})
	if _, err := cli.Checkout(t.Context(), url, wc); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"state", "commit_cache"} {
		if err := os.MkdirAll(filepath.Join(wc, ".filees", dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var paths []string
	for i := range 6 {
		paths = append(paths, fmt.Sprintf("photo-%02d.jpg", i))
	}
	paths = append(paths, "keep.txt")
	for _, rel := range paths {
		if err := os.WriteFile(filepath.Join(wc, rel), []byte("seed "+rel), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cli.Add(t.Context(), wc, paths); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.PropSet(t.Context(), wc, "svn:needs-lock", "*", []string{"keep.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cli.(interface {
		CommitWithRevision(context.Context, string, string, []string, string, bool) (string, int64, error)
	}).CommitWithRevision(t.Context(), wc, url, paths, "seed", false); err != nil {
		t.Fatal(err)
	}
	for _, rel := range paths[:6] {
		if err := os.Remove(filepath.Join(wc, rel)); err != nil {
			t.Fatal(err)
		}
	}
	unsent := filepath.Join(wc, "local-unsent.txt")
	if err := os.WriteFile(unsent, []byte("do not publish or replace"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var held atomic.Bool
	s := &commit.Service{Cli: cli, RepoURL: url, RequireSVNMetadata: true, SyncHeld: held.Load,
		Rules: commit.Rules{Window: 10 * time.Millisecond, NewLatency: time.Nanosecond, MaxBatchFiles: 2,
			SizeTiers: []commit.SizeTier{{Interval: time.Hour}}}, RepoMtx: &policyRaceMutex{token: make(chan struct{}, 1)}}
	wake, events, published := make(chan struct{}, 1), make(chan watcher.Event, 6), make(chan struct{}, 6)
	s.OnBatchPublished = func() {
		published <- struct{}{}
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	migrationDone, serviceDone := make(chan struct{}), make(chan struct{})
	var migrations atomic.Int32
	go func() {
		defer close(migrationDone)
		retryEditingPolicyMigration(ctx, wake, nil, s.RepoMtx, url, func(ctx context.Context, operation func() error) error {
			return s.WithWorkingCopyWrite(ctx, wc, operation)
		}, func(ctx context.Context) bool {
			migrations.Add(1)
			return applyEditingPolicyMigration(ctx, config.Repo{MaxBatchFiles: 2}, cli, wc, filepath.Join(wc, ".filees", "state"), "native-series", false, nil, talk.With("native-migration"))
		}, talk.With("native-retry"))
	}()
	go func() { defer close(serviceDone); s.Run(ctx, "native-series", wc, events) }()
	defer func() {
		held.Store(true)
		close(events)
		cancel()
		for _, done := range []chan struct{}{serviceDone, migrationDone} {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("native series did not stop")
			}
		}
	}()
	for _, rel := range paths[:6] {
		events <- watcher.Event{Path: filepath.Join(wc, rel), Rel: rel, Op: watcher.Deleted, Type: watcher.EntryFile}
	}
	deadline := time.After(40 * time.Second)
	for range 3 {
		select {
		case <-published:
		case <-deadline:
			t.Fatal("series stalled beside policy migration")
		}
	}
	select {
	case <-migrationDone:
	case <-deadline:
		t.Fatal("deferred migration did not complete after publication")
	}
	// Serialize with the final receipt retirement before reading counters.
	if err := s.WithWorkingCopyWrite(t.Context(), wc, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if s.RecoveryStats().CommitBatches != 3 || migrations.Load() < 1 {
		t.Fatal("missing batch/migration")
	}
	if got := run("svnlook", "youngest", repository); got != "5" {
		t.Fatalf("want seed + three batches + property-only migration, got %s", got)
	}
	if got := run("svnlook", "cat", repository, "keep.txt"); got != "seed keep.txt" {
		t.Fatal(got)
	}
	if properties, err := cli.PropList(t.Context(), wc, "svn:needs-lock"); err != nil || len(properties) != 0 {
		t.Fatalf("migration incomplete: %v %v", properties, err)
	}
	if got, err := os.ReadFile(unsent); err != nil || string(got) != "do not publish or replace" {
		t.Fatal("unsent local work changed", err)
	}
	if tree := run("svnlook", "tree", repository); strings.Contains(tree, "photo-") || strings.Contains(tree, "local-unsent") {
		t.Fatalf("wrong final tree: %s", tree)
	}
}
