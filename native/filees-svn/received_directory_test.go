//go:build native_svn_probe

package nativesvnprobe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReconcileEmptyIncomingDirectory(t *testing.T) {
	for _, mode := range []string{"conflict", "missing", "resident", "properties", "wrong-url", "wrong-uuid", "wrong-revision", "plain-add", "foreign-copy", "scheduled-missing"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, "old.txt")
			dir := filepath.Join(f.wc, "folder")
			if err := os.MkdirAll(filepath.Join(dir, "nested"), 0700); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, "nested/file"), "original repository bytes\n")
			f.svnRun(t, "add", "folder/nested")
			f.svnRun(t, "commit", "-m", "directory baseline")
			f.svnRun(t, "update")
			other := filepath.Join(f.root, "other")
			f.svnRun(t, "checkout", f.repoURL, other)
			f.svnRun(t, "delete", filepath.Join(other, "folder"))
			f.svnRun(t, "commit", other, "-m", "remote directory deletion")
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if mode != "missing" {
				f.svnRun(t, "update", "--depth", "empty", "folder")
			}
			f.svnRun(t, "update", "--depth", "empty", ".")
			uuid := strings.TrimSpace(string(f.svnRun(t, "info", "--show-item", "repos-uuid", ".")))
			revision := strings.TrimSpace(string(f.svnRun(t, "info", "--show-item", "revision", ".")))
			url := f.repoURL
			rel := "folder"
			switch mode {
			case "resident":
				write(t, filepath.Join(dir, "new.txt"), "new local work\n")
			case "properties":
				f.svnRun(t, "propset", "user:local", "keep", "folder")
			case "wrong-url":
				url += "/other"
			case "wrong-uuid":
				uuid = "00000000-0000-0000-0000-000000000000"
			case "wrong-revision":
				revision = "1"
			case "plain-add":
				rel = "fresh"
				if err := os.Mkdir(filepath.Join(f.wc, rel), 0700); err != nil {
					t.Fatal(err)
				}
				f.svnRun(t, "add", rel)
			case "foreign-copy":
				rel = "foreign"
				f.svnRun(t, "copy", f.repoURL+"/folder@2", rel)
				if err := os.RemoveAll(filepath.Join(f.wc, rel)); err != nil {
					t.Fatal(err)
				}
			case "scheduled-missing":
				write(t, filepath.Join(dir, "new.txt"), "new scheduled work\n")
				f.svnRun(t, "add", "folder/new.txt")
				if err := os.Remove(filepath.Join(dir, "new.txt")); err != nil {
					t.Fatal(err)
				}
			}
			before := f.status(t)
			ok := mode == "conflict" || mode == "missing"
			f.jsonCall(t, ok, "reconcile-empty-incoming-delete", "--disposable-wc", f.wc,
				"--url", url, "--uuid", uuid, "--revision", revision, "--", rel)
			after := f.status(t)
			if !ok && string(before) != string(after) {
				t.Fatalf("refusal changed metadata\nbefore%s\nafter%s", before, after)
			}
			if ok && (strings.Contains(string(after), "tree-conflicted") || strings.Contains(string(after), "item=\"missing\"")) {
				t.Fatal(string(after))
			}
			if got := strings.TrimSpace(string(f.svnRun(t, "info", "--show-item", "revision", f.repoURL))); got != "3" {
				t.Fatal("metadata repair changed remote revision", got)
			}
			if mode == "resident" {
				data, err := os.ReadFile(filepath.Join(dir, "new.txt"))
				if err != nil || string(data) != "new local work\n" {
					t.Fatal("local bytes changed", err)
				}
			}
		})
	}
}
