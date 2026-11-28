package commit

import (
	"bytes"
	"crypto/md5"
	"filees/internal/svnurl"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"filees/pkg/client"
	"filees/pkg/errmap"
	"filees/pkg/passport"
	"filees/pkg/talk"
	"filees/pkg/watcher"
)

// Two versions of one binary, followed by an unrelated repository revision.
// A current-base WC contains an unqueued copy of the older binary.
func TestOfflineReconciliationRealSVN(t *testing.T) {
	probe := os.Getenv("FILEES_SVN_PROBE")
	if probe == "" || runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("native desktop helper required")
	}
	root := t.TempDir()
	run := func(bin string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", bin, err, out)
		}
	}
	t.Cleanup(func() {
		if runtime.GOOS != "windows" {
			return
		}
		err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() {
				return os.Chmod(p, info.Mode()|0200)
			}
			return err
		})
		if err != nil {
			t.Error(err)
		}
	})
	repo, wc := filepath.Join(root, "repository"), filepath.Join(root, "working")
	repoURL := svnurl.File(repo)
	run("svnadmin", "create", repo)
	run("svn", "checkout", repoURL, wc)
	rel := "design.bin"
	live := filepath.Join(wc, rel)
	write := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	old, current := "first\x00", "second\x00"
	write(live, old)
	run("svn", "add", live)
	run("svn", "commit", "-m", "initial file", wc)
	write(live, current)
	run("svn", "commit", "-m", "new file version", wc)
	write(filepath.Join(wc, "unrelated"), "other")
	run("svn", "add", filepath.Join(wc, "unrelated"))
	run("svn", "propset", "svn:needs-lock", "yes", filepath.Join(wc, "unrelated"))
	run("svn", "commit", "-m", "unrelated", wc)
	run("svn", "update", wc)
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "commit_cache"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, local     string
		queued, archive bool
	}{
		{"identical", current, false, false}, {"offline edit", "edited\x00", false, false}, {"queued rollback", old, true, false}, {"stale file", old, false, true}, {"both changed", "independent\x00", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(live, tc.local)
			stamp := time.Date(2026, 11, 5, 9, 23, 3, 0, time.UTC)
			if tc.name == "both changed" {
				stamp = stamp.Add(time.Hour)
			}
			if err := os.Chtimes(live, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			cache := "[]"
			if tc.queued {
				cache = `[{"rel":"design.bin","op":"modified"}]`
			}
			write(filepath.Join(wc, ".filees", "commit_cache", "cache.json"), cache)
			cli := client.New(client.Options{NativeSVNPath: probe, Timeout: 20 * time.Second})
			var journal bytes.Buffer
			observedMD5 := ""
			if tc.name == "offline edit" {
				observedMD5 = fmt.Sprintf("%x", md5.Sum([]byte(current)))
			}
			if tc.name == "both changed" {
				observedMD5 = fmt.Sprintf("%x", md5.Sum([]byte(old)))
			}
			detected := ""
			s := &Service{Cli: cli, RepoURL: repoURL, Logger: talk.With("offline-test"), ErrSink: errmap.NewSink(&journal, "test"), CapturePublication: func(paths []string) (*watcher.PublicationSnapshot, error) {
				return &watcher.PublicationSnapshot{Entries: []watcher.PublicationEntry{{Path: rel, Present: true, Size: int64(len(tc.local)), Mtime: stamp.Unix(), MD5: observedMD5}}}, nil
			}}
			s.RedetectFileModification = func(rel string) { detected = rel }
			before, err := cli.Status(t.Context(), wc, []string{rel})
			if err != nil {
				t.Fatal(err)
			}
			s.ReconcileOfflineFiles(t.Context(), wc, before)
			copies, err := filepath.Glob(filepath.Join(wc, kolizjeDir, "conflicted-copy-*", "design ("+stamp.UTC().Format("2006-01-02 15-04-05 UTC")+").bin"))
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(live)
			if err != nil {
				t.Fatal(err)
			}
			if (detected == rel) != (tc.name == "offline edit") {
				t.Fatalf("new edit detection: %q", detected)
			}
			if !tc.archive {
				if string(got) != tc.local || len(copies) != 0 {
					t.Fatalf("changed ordinary path: %q copies %v", got, copies)
				}
				return
			}
			if string(got) != current || len(copies) != 1 {
				t.Fatalf("working %q copies %v journal %s", got, copies, journal.String())
			}
			saved, err := os.ReadFile(copies[0])
			if err != nil || string(saved) != tc.local {
				t.Fatalf("saved %q: %v", saved, err)
			}
			after, err := cli.Status(t.Context(), wc, []string{rel})
			if err != nil || len(after) != 1 || after[0].Item != "normal" {
				t.Fatalf("status %+v %v", after, err)
			}
			if !strings.Contains(journal.String(), "recon.conflict") {
				t.Fatal("missing conflict notice")
			}
			head, err := cli.Revision(t.Context(), repoURL)
			if err != nil || head != 3 {
				t.Fatalf("server r%d: %v", head, err)
			}
			if tc.name == "both changed" {
				skipped, err := passport.ClearNeedsLock(t.Context(), cli, wc, "offline-fixture", 100)
				if err != nil || skipped != 0 {
					t.Fatalf("policy migration skipped=%d: %v", skipped, err)
				}
				props, err := cli.PropList(t.Context(), wc, "svn:needs-lock")
				if err != nil || len(props) != 0 {
					t.Fatalf("policy still active: %v %v", props, err)
				}
				out, err := exec.CommandContext(t.Context(), "svn", "cat", repoURL+"/"+rel).Output()
				if err != nil || string(out) != current {
					t.Fatalf("migration changed server file: %q %v", out, err)
				}
			}
		})
	}
}
