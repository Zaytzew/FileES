package watcher

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testStorm(t *testing.T) (*changeStorm, *time.Time) {
	t.Helper()
	s, err := newChangeStorm(filepath.Join(t.TempDir(), "change-storm.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	return s, &now
}

func TestStormRequiresDurableDrainAndTwoQuietFullScans(t *testing.T) {
	s, now := testStorm(t)
	s.start()
	s.collected(stormThreshold)
	s.complete(true, stormThreshold)
	if s.status() == nil {
		t.Fatal("storm not held")
	}
	*now = now.Add(time.Hour)
	s.complete(true, 0)
	s.complete(true, 0)
	if s.status().QuietScans != 0 {
		t.Fatal("undrained events counted as quiet")
	}
	s.accepted(stormThreshold)
	s.complete(true, 0)
	*now = now.Add(29 * time.Second)
	s.complete(true, 0)
	if s.status() == nil {
		t.Fatal("resumed before 30 seconds")
	}
	*now = now.Add(time.Second)
	s.complete(true, 0)
	if s.status() != nil {
		t.Fatal("quiet folder did not resume")
	}
	if _, err := os.Stat(s.path); !os.IsNotExist(err) {
		t.Fatalf("marker retained: %v", err)
	}
}

func TestStormIncompleteScanAndRecurringChangesRestartQuietWindow(t *testing.T) {
	s, now := testStorm(t)
	s.restored(5000)
	for _, valid := range []bool{false, true} {
		s.complete(true, 0)
		*now = now.Add(time.Minute)
		if valid {
			s.collected(1)
			s.accepted(1)
		}
		changes := 0
		if valid {
			changes = 1
		}
		s.complete(valid, changes)
		if s.status() == nil || s.status().QuietScans != 0 {
			t.Fatal("invalid/changing tree released fence")
		}
	}
}

func TestStormRestartRequiresNewObservationsAndIsPerFolder(t *testing.T) {
	s, _ := testStorm(t)
	s.restored(1000)
	restarted, err := newChangeStorm(s.path)
	if err != nil || restarted.status() == nil || restarted.status().QuietScans != 0 {
		t.Fatal(restarted, err)
	}
	other, _ := testStorm(t)
	if other.status() != nil {
		t.Fatal("storm leaked to unrelated folder")
	}
	if err := os.WriteFile(s.path, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := newChangeStorm(s.path); err == nil {
		t.Fatal("corrupt marker silently admitted publication")
	}
}

func TestStormPersistenceFailureFailsClosed(t *testing.T) {
	s, now := testStorm(t)
	s.path = filepath.Join(t.TempDir(), "missing", "storm.json")
	s.collected(stormThreshold)
	s.accepted(stormThreshold)
	*now = now.Add(time.Hour)
	s.complete(true, 0)
	s.complete(true, 0)
	if status := s.status(); status == nil || status.Detail == "" {
		t.Fatal("failed persistence released fence")
	}
}

func TestStormScannerHoldsBeforeFirstEventAndDoesNotDropObservations(t *testing.T) {
	wc := t.TempDir()
	state := filepath.Join(wc, ".filees", "state")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := NewScanner(Options{WC: wc, StatePath: filepath.Join(state, "manifest.json")})
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan Event, stormThreshold+10)
	s.scanCycle(context.Background(), events) // baseline
	for i := 0; i < stormThreshold; i++ {
		if err := os.WriteFile(filepath.Join(wc, fmt.Sprintf("photo-%04d.jpg", i)), []byte("photo"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	baseline, err := os.ReadFile(s.statePath)
	if err != nil {
		t.Fatal(err)
	}
	// An unbuffered output proves the hold is already active BEFORE delivery.
	out := make(chan Event)
	done := make(chan struct{})
	go func() { s.scanCycle(context.Background(), out); close(done) }()
	for i := 0; i < stormThreshold; i++ {
		select {
		case <-out:
			if !s.ChangeStormPaused() {
				t.Fatal("event escaped before storm fence")
			}
			if i == 0 {
				if err := s.SaveState(s.statePath); err != nil {
					t.Fatal(err)
				}
				current, err := os.ReadFile(s.statePath)
				if err != nil || !bytes.Equal(current, baseline) {
					t.Fatal("unaccepted storm overwrote restart baseline", err)
				}
			}
			s.AcceptStormEvents(1)
		case <-time.After(5 * time.Second):
			t.Fatal("scanner stalled")
		}
	}
	<-done
	if s.ChangeStormStatus().PendingEvents != 0 {
		t.Fatal("event accounting leaked")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	s.scanCycle(cancelled, events)
	if s.ChangeStormStatus().QuietScans != 0 {
		t.Fatal("cancelled scan counted as quiet")
	}
}
