package snapshotfile

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func waitForRefs(t *testing.T, path string, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		gates.Lock()
		gate := gates.paths[pathKey(path)]
		got := 0
		if gate != nil {
			got = gate.refs
		}
		gates.Unlock()
		if got == want {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("gate for %q did not reach %d owners/waiters", path, want)
}

func hold(t *testing.T, path string, write bool) func() {
	t.Helper()
	release := acquire(path, write)
	var once sync.Once
	done := func() { once.Do(release) }
	t.Cleanup(done)
	return done
}

func fixture(t *testing.T) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cache.json")
	temporary := path + ".new"
	for name, data := range map[string]string{path: "old", temporary: "new"} {
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return path, temporary
}

func TestReplacementWaitsForSamePathReadersButNotOtherPaths(t *testing.T) {
	path, temporary := fixture(t)
	release := hold(t, path, false)
	done := make(chan error, 1)
	// Clean spelling aliases share the same gate; case aliases do on Windows.
	alias := filepath.Join(filepath.Dir(path), ".", filepath.Base(path))
	if runtime.GOOS == "windows" {
		alias = strings.ToUpper(alias)
	}
	go func() { done <- Replace(temporary, alias) }()
	waitForRefs(t, path, 2)
	select {
	case err := <-done:
		t.Fatalf("replacement bypassed the read gate: %v", err)
	default:
	}
	other, otherTemporary := fixture(t)
	if err := Replace(otherTemporary, other); err != nil {
		t.Fatal(err)
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replacement did not resume")
	}
	waitForRefs(t, path, 0)
	raw, err := ReadFile(path)
	if err != nil || string(raw) != "new" {
		t.Fatalf("published snapshot = %q, %v", raw, err)
	}
}

func TestReadFileWaitsForReplacementGate(t *testing.T) {
	path, _ := fixture(t)
	release := hold(t, path, true)
	done := make(chan error, 1)
	go func() {
		raw, err := ReadFile(path)
		if err == nil && string(raw) != "old" {
			err = fmt.Errorf("unexpected snapshot %q", raw)
		}
		done <- err
	}()
	waitForRefs(t, path, 2)
	select {
	case err := <-done:
		t.Fatalf("read bypassed the replacement gate: %v", err)
	default:
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("read did not resume")
	}
	waitForRefs(t, path, 0)
}

func TestConcurrentSnapshotsRemainWholeAndGatesAreReclaimed(t *testing.T) {
	path, _ := fixture(t)
	a, b := bytes.Repeat([]byte("a"), 32768), bytes.Repeat([]byte("b"), 32768)
	if err := os.WriteFile(path, a, 0600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	errs := make(chan error, 4)
	var readers sync.WaitGroup
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				raw, err := ReadFile(path)
				if err == nil && !bytes.Equal(raw, a) && !bytes.Equal(raw, b) {
					err = fmt.Errorf("torn snapshot: %d bytes", len(raw))
				}
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	var writeErr error
	for i := 0; i < 80; i++ {
		data := a
		if i%2 == 0 {
			data = b
		}
		tmp := path + ".replacement"
		if writeErr = os.WriteFile(tmp, data, 0600); writeErr != nil {
			break
		}
		if writeErr = Replace(tmp, path); writeErr != nil {
			break
		}
	}
	close(stop)
	readers.Wait()
	close(errs)
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	for err := range errs {
		t.Error(err)
	}
	waitForRefs(t, path, 0)
}

func TestFailedOperationsReleaseTheirGate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")
	if _, err := ReadFile(path); !os.IsNotExist(err) {
		t.Fatalf("missing read = %v", err)
	}
	if err := Replace(path+".missing", path); !os.IsNotExist(err) {
		t.Fatalf("missing temporary file = %v", err)
	}
	waitForRefs(t, path, 0)
}
