//go:build native_svn_probe && windows

package commit

import (
	"errors"
	"filees/internal/svnurl"
	"filees/pkg/client"
	"filees/pkg/watcher"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReceivedDirectoriesNativePipeline(t *testing.T) {
	for _, conflicted := range []bool{false, true} {
		name := "stale-base"
		if conflicted {
			name = "incoming-conflict"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Cleanup(func() {
				_ = filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
					if err == nil && e.Type().IsRegular() {
						_ = os.Chmod(p, 0600)
					}
					return nil
				})
			})
			run := func(dir, bin string, args ...string) string {
				t.Helper()
				if bin == "svn" {
					args = append([]string{"--non-interactive"}, args...)
				}
				c := exec.CommandContext(t.Context(), bin, args...)
				c.Dir = dir
				out, err := c.CombinedOutput()
				if err != nil {
					t.Fatalf("%s %v: %v %s", bin, args, err, out)
				}
				return string(out)
			}
			repo, seed, wc := filepath.Join(root, "repo"), filepath.Join(root, "seed"), filepath.Join(root, "anchor")
			run(root, "svnadmin", "create", repo)
			uri := svnurl.File(repo)
			run(root, "svn", "checkout", "--quiet", uri, seed)
			if err := os.MkdirAll(filepath.Join(seed, "old/nested"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(seed, "old/nested/file.txt"), []byte("remote old"), 0600); err != nil {
				t.Fatal(err)
			}
			run(seed, "svn", "add", "--quiet", "old")
			run(seed, "svn", "commit", "--quiet", "-m", "base")
			run(root, "svn", "checkout", "--quiet", uri, wc)
			run(seed, "svn", "delete", "--quiet", "old")
			run(seed, "svn", "commit", "--quiet", "-m", "remote deletion")
			// Only this disposable fixture subtree is removed to emulate CFAPI projection.
			if err := os.RemoveAll(filepath.Join(wc, "old")); err != nil {
				t.Fatal(err)
			}
			if conflicted {
				run(wc, "svn", "update", "--depth", "empty", "old")
			}
			run(wc, "svn", "update", "--depth", "empty", ".")
			for _, p := range []string{".filees/state", ".filees/commit_cache"} {
				if err := os.MkdirAll(filepath.Join(wc, p), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(wc, "new.txt"), []byte("real local change"), 0600); err != nil {
				t.Fatal(err)
			}
			helper := os.Getenv("FILEES_SVN_PROBE")
			if helper == "" {
				t.Fatal("FILEES_SVN_PROBE required")
			}
			s := &Service{Anchor: true, Cli: client.New(client.Options{NativeSVNPath: helper, Timeout: 15 * time.Second}), RepoURL: uri, wc: wc, repoID: "received-fixture", UUID: "received-fixture", Rules: Rules{MaxBatchFiles: 100, MaxBatchBytes: 1 << 20, NewLatency: time.Hour}, staging: map[string]*stageItem{}, cachePath: filepath.Join(wc, ".filees/commit_cache/cache.json")}
			s.AnchorMergeRevision = func() (int64, error) { return 2, nil }
			s.AnchorProjection = func(f func(AnchorProjectionSnapshot) error) error {
				return f(AnchorProjectionSnapshot{Revision: 2, Nodes: map[string]string{}})
			}
			scan, err := watcher.NewScanner(watcher.Options{WC: wc, StatePath: filepath.Join(wc, ".filees/state/scanner.json"), ScanPeriod: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			s.FenceReceivedDirectories = scan.WithReceivedDirectoriesMutation
			for _, rel := range []string{"old", "old/nested"} {
				op := watcher.Deleted
				if rel == "old" && conflicted {
					op = watcher.Added
				}
				s.addEvent(watcher.Event{Rel: rel, Path: filepath.Join(wc, rel), Op: op, Type: watcher.EntryDir})
			}
			s.addEvent(watcher.Event{Rel: "new.txt", Path: filepath.Join(wc, "new.txt"), Op: watcher.Added, Type: watcher.EntryFile})
			if err := s.tryCommitMode(t.Context(), wc, false); !errors.Is(err, ErrWorkingCopyRecoveryPending) {
				t.Fatalf("expected ordinary recovery before publication: %v", err)
			}
			if len(s.staging) != 1 || s.staging["new.txt"] == nil || hasReceivedDirectoryIntent(wc) {
				t.Fatal("wrong queue after reconciliation", s.staging)
			}
			if got := strings.TrimSpace(run(root, "svnlook", "youngest", repo)); got != "2" {
				t.Fatal("repair created remote commit", got)
			}
			if _, err := s.RecoverWorkingCopy(t.Context(), wc); err != nil {
				t.Fatal("ordinary recovery", err)
			}
			if HasPendingWorkingCopyRecovery(wc) {
				t.Fatal("recovery marker remains")
			}
			if err := s.tryCommitMode(t.Context(), wc, true); err != nil {
				t.Fatal("real publication", err)
			}
			if got := strings.TrimSpace(run(root, "svnlook", "youngest", repo)); got != "3" {
				t.Fatal("missing real commit", got)
			}
			if got := run(root, "svn", "cat", uri+"/new.txt"); got != "real local change" {
				t.Fatal(got)
			}
			if got := run(root, "svn", "list", "-R", uri); strings.Contains(got, "old/") {
				t.Fatal("resurrected server-deleted directory", got)
			}
			if got := run(wc, "svn", "status", "--xml"); strings.Contains(got, "tree-conflicted=\"true\"") {
				t.Fatal(got)
			}
		})
	}
}
