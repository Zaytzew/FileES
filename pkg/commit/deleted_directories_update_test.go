package commit

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filees/pkg/watcher"
)

type directoryRefreshClient struct {
	stagingClient
	updateOut string
	updateErr error
	deletes   int
}

func (c *directoryRefreshClient) UpdateDepthEmpty(_ context.Context, _ string, paths []string) (string, error) {
	c.updatedEmpty = append(c.updatedEmpty, paths...)
	return c.updateOut, c.updateErr
}

func (c *directoryRefreshClient) Delete(context.Context, string, []string) (string, error) {
	c.deletes++
	return "", nil
}

func TestDeletedDirectoryRefreshFailureRetainsStagingForAutomaticRetry(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(map[bool]string{false: "later batch failure", true: "later batch conflict"}[conflict], func(t *testing.T) {
			wc := t.TempDir()
			cli := &directoryRefreshClient{stagingClient: stagingClient{statuses: map[string]string{"album": "missing"}}}
			if conflict {
				cli.updateOut = `{"schema":"filees.native-svn/v1","ok":true,"revision":8,"conflicts":["album"],"changes":[]}`
			} else {
				cli.updateErr = errors.New("native update batch 2/3: injected failure")
			}
			s := &Service{Cli: cli, wc: wc, cachePath: filepath.Join(wc, ".filees", "commit_cache", "cache.json"), Rules: Rules{MaxBatchFiles: 1000}, staging: map[string]*stageItem{
				"album": {Rel: "album", Abs: filepath.Join(wc, "album"), IsDir: true, Op: watcher.Deleted, FirstSeen: time.Now().Add(-time.Hour)},
			}}
			if err := s.saveCacheChecked(); err != nil {
				t.Fatal(err)
			}
			if err := s.tryCommit(t.Context(), wc); err == nil || !strings.Contains(err.Error(), "update deleted directories") {
				t.Fatalf("unsafe refresh result accepted: %v", err)
			}
			if cli.deletes != 0 || cli.commits != 0 || len(s.staging) != 1 {
				t.Fatalf("failure discarded/committed intent: deletes=%d commits=%d staging=%d", cli.deletes, cli.commits, len(s.staging))
			}
			cli.updateErr, cli.updateOut = nil, `{"schema":"filees.native-svn/v1","ok":true,"revision":8,"conflicts":[],"changes":[]}`
			restored := &Service{Cli: cli, wc: wc, cachePath: s.cachePath, Rules: s.Rules, staging: map[string]*stageItem{}}
			restored.loadCache()
			s = restored
			if err := s.tryCommit(t.Context(), wc); err != nil {
				t.Fatal(err)
			}
			if cli.deletes != 1 || cli.commits != 1 || len(s.staging) != 0 {
				t.Fatalf("retry did not finish: deletes=%d commits=%d staging=%d", cli.deletes, cli.commits, len(s.staging))
			}
		})
	}
}
