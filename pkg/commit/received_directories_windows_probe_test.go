//go:build windows && native_cfapi_probe && !nocfapi

package commit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filees/pkg/client"
	"filees/pkg/cloudfiles"
	"filees/pkg/watcher"
)

type projectedDirectoryStatus struct{ client.Client }

func (projectedDirectoryStatus) Status(_ context.Context, _ string, paths []string) ([]client.StatusEntry, error) {
	var out []client.StatusEntry
	for _, rel := range paths {
		out = append(out, client.StatusEntry{Path: rel, Item: "unversioned", Props: "none"})
	}
	return out, nil
}

func TestReceivedDirectoriesNativeCFAPISeedsBeforeLatency(t *testing.T) {
	helper := os.Getenv("FILEES_CFAPI")
	if !filepath.IsAbs(helper) {
		t.Fatal("FILEES_CFAPI must name the actual helper")
	}
	wc := t.TempDir()
	run := func(input string, args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, helper, args...)
		cmd.Stdin = strings.NewReader(input)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("CFAPI %v: %s %v", args, out, err)
		}
	}
	run("", "register", "--root", wc, "--identity", "received-directory-fixture")
	t.Cleanup(func() { run("", "unregister", "--root", wc) })
	run("d\t0\tremote-dir\tremote-dir\n", "placeholders", "--root", wc)
	if !cloudfiles.IsPlaceholder(filepath.Join(wc, "remote-dir")) {
		t.Fatal("fixture is not a real CFAPI placeholder")
	}
	for _, p := range []string{".filees/state", ".filees/commit_cache", "local-dir"} {
		if err := os.MkdirAll(filepath.Join(wc, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	s := &Service{Anchor: true, Cli: projectedDirectoryStatus{}, wc: wc, RepoURL: "svn://fixture/repo", cachePath: filepath.Join(wc, ".filees/commit_cache/cache.json"), staging: map[string]*stageItem{}}
	now := time.Now()
	for _, rel := range []string{"remote-dir", "local-dir", "remote-dir/new-local-file"} {
		s.staging[rel] = &stageItem{Rel: rel, Abs: filepath.Join(wc, filepath.FromSlash(rel)), IsDir: rel != "remote-dir/new-local-file", Op: watcher.Added, FirstSeen: now, LastSeen: now, ver: 1}
	}
	s.AnchorProjection = func(f func(AnchorProjectionSnapshot) error) error {
		return f(AnchorProjectionSnapshot{Revision: 7, Nodes: map[string]string{"remote-dir": "dir"}})
	}
	if err := s.reconcileReceivedDirectories(t.Context(), wc); err != nil {
		t.Fatal(err)
	}
	if s.staging["remote-dir"] != nil || s.staging["local-dir"] == nil || s.staging["remote-dir/new-local-file"] == nil {
		t.Fatal("directory filter lost real work", s.staging)
	}
}
