package commit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCacheResumeRebindsDerivedAbsolutePaths(t *testing.T) {
	for _, sourceExists := range []bool{false, true} {
		t.Run(map[bool]string{false: "retired-source", true: "source-path-reused"}[sourceExists], func(t *testing.T) {
			root := t.TempDir()
			old, wc := filepath.Join(root, "old"), filepath.Join(root, "target")
			cache := filepath.Join(wc, ".filees", "commit_cache", "cache.json")
			if err := os.MkdirAll(filepath.Dir(cache), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wc, "new.txt"), []byte("unpublished target"), 0600); err != nil {
				t.Fatal(err)
			}
			if sourceExists {
				if err := os.MkdirAll(old, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(old, "new.txt"), []byte("unrelated source occupant"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			entry := cacheEntry{Rel: "new.txt", Abs: filepath.Join(old, "new.txt"), Op: "added", FirstSeen: time.Now().Add(-time.Hour)}
			raw, _ := json.Marshal([]cacheEntry{entry})
			if err := os.WriteFile(cache, raw, 0600); err != nil {
				t.Fatal(err)
			}
			cli := &stagingClient{statuses: map[string]string{"new.txt": "unversioned"}, commitOut: "Committed revision 2."}
			s := &Service{Cli: cli, wc: wc, staging: map[string]*stageItem{}, cachePath: cache, Rules: Rules{NewLatency: time.Nanosecond, MaxBatchFiles: 10}}
			s.loadCache()
			if got := s.staging[entry.Rel].Abs; got != filepath.Join(wc, entry.Rel) {
				t.Errorf("restored absolute path = %s, want target", got)
			}
			if err := s.tryCommit(t.Context(), wc); err != nil {
				t.Fatal(err)
			}
			if cli.commits != 1 || cli.adds != 1 {
				t.Fatalf("present target discarded: adds=%d commits=%d pending=%d", cli.adds, cli.commits, len(s.staging))
			}
		})
	}
}

func TestCacheResumeRebindPreservesQueueIntentAndReceiptFields(t *testing.T) {
	s := intentFixture(t)
	entries := []cacheEntry{}
	for _, op := range []string{"added", "modified", "deleted", "renamed", "rename_uncertain"} {
		entries = append(entries, cacheEntry{Rel: op, Abs: filepath.Join(t.TempDir(), op), OldRel: "old-name", Op: op, RenameVerified: true, MoveScheduled: true, ResolutionID: "resolution", FirstSeen: time.Now().Add(-time.Hour), LastSeen: time.Now()})
	}
	receipts := []intentReceipt{{PlanID: "retained-plan"}}
	raw, err := json.Marshal(intentCacheValue(entries, receipts))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.cachePath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	s.loadCache()
	for _, e := range entries {
		got := s.staging[e.Rel]
		if got.Abs != filepath.Join(s.wc, e.Rel) || got.OldRel != e.OldRel || got.ResolutionID != e.ResolutionID || !got.RenameVerified || !got.MoveScheduled || !got.FirstSeen.Equal(e.FirstSeen) || !got.LastSeen.Equal(e.LastSeen) || opName(got.Op) != e.Op {
			t.Fatalf("rebind changed queue intent: %+v", got)
		}
	}
	if len(s.intentReceipts) != 1 || s.intentReceipts[0].PlanID != receipts[0].PlanID {
		t.Fatal("receipt lost")
	}
}
