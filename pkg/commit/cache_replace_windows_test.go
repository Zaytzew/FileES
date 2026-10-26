//go:build windows

package commit

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// A Windows reader prevents MoveFileEx replacing its destination. The IPC
// status reader can create precisely this overlap; no antivirus is required.
func TestCacheReplacementSurvivesTransientWindowsReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.json")
	old := []byte("[\"previous\"]\n")
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	closed := make(chan error, 1)
	go func() {
		time.Sleep(30 * time.Millisecond)
		closed <- reader.Close()
	}()
	err = atomicWriteJSONSliceInExistingDir(path, []string{"next"})
	if closeErr := <-closed; closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatalf("short-lived reader must not fail queue persistence: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(raw, []byte("[\n  \"next\"\n]\n")) {
		t.Fatalf("new snapshot = %q, %v", raw, err)
	}
}

func TestCacheReplacementPersistentWindowsReaderPreservesPreviousQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.json")
	old := []byte("[\"previous\"]\n")
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	started := time.Now()
	err = atomicWriteJSONSliceInExistingDir(path, []string{"next"})
	if err == nil {
		t.Fatal("persistent blocker must remain an explicit error")
	}
	if time.Since(started) > 3*time.Second {
		t.Fatal("cache retry was not bounded")
	}
	raw, readErr := os.ReadFile(path)
	if readErr != nil || !bytes.Equal(raw, old) {
		t.Fatalf("previous queue changed on failed replacement: %q, %v", raw, readErr)
	}
	leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".filees-cache-*.tmp"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v, %v", leftovers, err)
	}
}

func TestFailedCacheReplacementRetainsMemoryQueueAndIntentReceipts(t *testing.T) {
	s := intentFixture(t)
	s.intentReceipts = []intentReceipt{{PlanID: "accepted-before-failure", RepoID: s.repoID, Fingerprint: "retained-proof"}}
	if err := s.saveCacheChecked(); err != nil {
		t.Fatal(err)
	}
	previous, err := os.ReadFile(s.cachePath)
	if err != nil {
		t.Fatal(err)
	}
	entries := s.intentEntriesLocked()
	receipts := append([]intentReceipt(nil), s.intentReceipts...)
	reader, err := os.Open(s.cachePath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := s.saveCacheChecked(); err == nil {
		t.Fatal("held destination must report failure")
	}
	if !reflect.DeepEqual(entries, s.intentEntriesLocked()) || !reflect.DeepEqual(receipts, s.intentReceipts) {
		t.Fatal("failed durable write changed queue or accepted decisions")
	}
	current, err := os.ReadFile(s.cachePath)
	if err != nil || !bytes.Equal(previous, current) {
		t.Fatalf("failed write changed previous snapshot: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.saveCacheChecked(); err != nil {
		t.Fatalf("normal persistence did not resume after reader closed: %v", err)
	}
}
