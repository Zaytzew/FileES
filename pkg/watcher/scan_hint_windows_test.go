package watcher

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unicode/utf16"
)

func notification(name string) []byte {
	u := utf16.Encode([]rune(name))
	b := make([]byte, 12+len(u)*2)
	b[4] = 3
	binary.LittleEndian.PutUint32(b[8:], uint32(2*len(u)))
	for i, v := range u {
		binary.LittleEndian.PutUint16(b[12+2*i:], v)
	}
	return b
}

func TestNotificationLossAndPrivateChurn(t *testing.T) {
	private := notification(`.filees\state\md5.backlog.json`)
	if relevantNotification(private) {
		t.Fatal("private bookkeeping woke scan")
	}
	for _, p := range []string{`.filees\tickets\a`, `.filees\user_ignore.cfg`, `.filees\state\manifest.json`, `資料\rysunek.dwg`} {
		if !relevantNotification(notification(p)) {
			t.Fatalf("missed %s", p)
		}
	}
	n := (len(private) + 3) &^ 3
	b := make([]byte, n)
	copy(b, private)
	binary.LittleEndian.PutUint32(b, uint32(n))
	if !relevantNotification(append(b, notification("file")...)) {
		t.Fatal("missed edit after private node")
	}
	for _, bad := range [][]byte{nil, {0, 0, 0, 0}, b, private[:len(private)-1]} {
		if !relevantNotification(bad) {
			t.Fatal("accepted loss/truncation as quiet")
		}
	}
}

func hintFixture(t testing.TB) (string, *Scanner) {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{".svn", ".filees/state", ".filees/tickets", "nested"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	s, err := NewScanner(Options{WC: root, StatePath: filepath.Join(root, ".filees/state/manifest.json"), ScanPeriod: 25 * time.Millisecond, DeletedDebounce: 100 * time.Millisecond, RequireSVNMetadata: true, RequireRenameIdentity: true})
	if err != nil {
		t.Fatal(err)
	}
	return root, s
}

func TestNativeNotificationQuietWakeDebounceAndShutdown(t *testing.T) {
	root, s := hintFixture(t)
	h := openScanHint(root)
	if h == nil {
		t.Fatal("no change notification on fixture volume")
	}
	h.close()
	ctx, cancel := context.WithCancel(context.Background())
	ch := s.Start(ctx)
	t.Cleanup(func() {
		cancel()
		for range ch {
		}
	})
	seq := func() uint64 { s.scanMu.Lock(); defer s.scanMu.Unlock(); return s.sequence }
	// Let the new baseline notification drain before counting quiet ticks.
	deadline := time.Now().Add(3 * time.Second)
	for seq() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	first := seq()
	if first < 2 {
		t.Fatal("no baseline follow-up")
	}
	// The file notification for promotion of the initial manifest can be
	// delivered in a separate buffer after the first follow-up scan.
	for range 3 {
		time.Sleep(75 * time.Millisecond)
		n := seq()
		if n == first {
			break
		}
		first = n
	}
	for range 10 {
		if err := os.WriteFile(filepath.Join(root, ".filees/state/private.json"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Millisecond)
	}
	if n := seq(); n != first {
		t.Fatalf("private churn: %d extra scans", n-first)
	}
	wait := func(rel string, op OpType) {
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for {
			select {
			case e := <-ch:
				if e.Rel == rel && e.Op == op {
					return
				}
			case <-timer.C:
				t.Fatalf("missing %s op=%d", rel, op)
			}
		}
	}
	p := filepath.Join(root, "nested", "plan.txt")
	if err := os.WriteFile(p, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	wait("nested/plan.txt", Added)
	if err := os.WriteFile(p, []byte("edit two"), 0600); err != nil {
		t.Fatal(err)
	}
	wait("nested/plan.txt", Modified)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	wait("nested/plan.txt", Deleted)
	if err := os.WriteFile(filepath.Join(root, ".filees/tickets/new"), []byte("t"), 0600); err != nil {
		t.Fatal(err)
	}
	wait(".filees/tickets/new", Added)
	if err := os.WriteFile(p, []byte("shutdown"), 0600); err != nil {
		t.Fatal(err)
	}
	cancel()
	wait("nested/plan.txt", Added)
}

func TestIdleHintNeverOverridesPendingWork(t *testing.T) {
	_, s := hintFixture(t)
	s.scanComplete = true
	if !s.canSkipWalk() {
		t.Fatal("idle fixture not quiet")
	}
	s.scanComplete = false
	if s.canSkipWalk() {
		t.Fatal("incomplete walk")
	}
	s.scanComplete = true
	s.missingSince["x"] = time.Now()
	if s.canSkipWalk() {
		t.Fatal("deletion debounce")
	}
	delete(s.missingSince, "x")
	s.pendingMD5["x"] = pendingMD5Entry{}
	if s.canSkipWalk() {
		t.Fatal("hash backlog result")
	}
	delete(s.pendingMD5, "x")
	s.publicationPending = func() bool { return true }
	if s.canSkipWalk() {
		t.Fatal("recovery pending")
	}
	s.publicationPending = nil
	s.storm.held = true
	if s.canSkipWalk() {
		t.Fatal("held storm")
	}
	s.storm.held = false
	if err := os.WriteFile(s.busyPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if s.canSkipWalk() {
		t.Fatal("busy WC")
	}
}

type silentHint struct{}

func (silentHint) changed() bool { return false }
func (silentHint) close()        {}

func TestSafetyWalkFindsEditWithoutNotification(t *testing.T) {
	root, s := hintFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	events := make(chan Event, 32)
	go func() { defer close(done); s.loopWithHint(ctx, events, silentHint{}, 180*time.Millisecond) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, known := s.WorkingCopySize(); known {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no baseline")
		}
		time.Sleep(time.Millisecond)
	}
	if err := os.WriteFile(filepath.Join(root, "missed"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-events:
		if e.Rel != "missed" || e.Op != Added {
			t.Fatal(e)
		}
	case <-time.After(time.Second * 3):
		t.Fatal("missed notification never recovered")
	}
}

func TestNativeNotificationRejectsReplacedRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "wc")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	h := openScanHint(root)
	if h == nil {
		t.Fatal("no hint")
	}
	defer h.close()
	if h.changed() {
		t.Fatal("new subscription dirty")
	}
	renameLiveDir(t, root, filepath.Join(parent, "old"))
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if !h.changed() || !h.changed() {
		t.Fatal("replacement suppressed periodic scan")
	}
}

func BenchmarkQuietWindowsWC(b *testing.B) {
	root, s := hintFixture(b)
	for i := range 1024 {
		if err := os.WriteFile(filepath.Join(root, "nested", fmt.Sprintf("item%d", i)), nil, 0600); err != nil {
			b.Fatal(err)
		}
	}
	ch := make(chan Event, 2048)
	s.scanCycle(context.Background(), ch)
	b.Run("full", func(b *testing.B) {
		for b.Loop() {
			s.scanCycle(context.Background(), ch)
		}
	})
	h := openScanHint(root)
	if h == nil {
		b.Fatal("no hint")
	}
	defer h.close()
	b.Run("idle", func(b *testing.B) {
		for b.Loop() {
			if h.changed() || !s.canSkipWalk() {
				b.Fatal("unexpected walk")
			}
		}
	})
}
