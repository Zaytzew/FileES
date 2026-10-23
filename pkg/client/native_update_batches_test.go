package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The existing native-ra process fixture still checks feature/info routing;
// only its update response varies with the exact targets received here.
func fakeNativeUpdateBatch() {
	var paths []string
	for i, arg := range os.Args {
		if arg == "--" {
			paths = os.Args[i+1:]
			break
		}
	}
	conflicts := []string{}
	changes := []map[string]string{}
	for _, path := range paths {
		if path == os.Getenv("FILEES_TEST_RA_UPDATE_WAIT") {
			time.Sleep(10 * time.Second)
		}
		if path == os.Getenv("FILEES_TEST_RA_UPDATE_FAIL") {
			fmt.Print(`{"schema":"filees.native-svn/v1","ok":false,"error":"injected update failure"}`)
			return
		}
		if path == os.Getenv("FILEES_TEST_RA_UPDATE_MALFORMED") {
			fmt.Print(`{"schema":"filees.native-svn/v1","ok":true,"revision":8,"conflicts":[],"changes":[{"path":"../escape","action":"U"}]}`)
			return
		}
		if path == os.Getenv("FILEES_TEST_RA_UPDATE_CONFLICT") {
			conflicts = append(conflicts, path)
		} else {
			changes = append(changes, map[string]string{"path": path, "action": "U"})
		}
	}
	json.NewEncoder(os.Stdout).Encode(map[string]any{"schema": nativeSchema, "ok": true,
		"revision": 7 + len(paths), "conflicts": conflicts, "changes": changes})
}

func updateBatchFixture(t *testing.T) (*execClient, string, string) {
	t.Helper()
	c := raFake(t, `{"schema":"filees.native-svn/v1","ok":true,"revision":7,"conflicts":[],"changes":[]}`)
	t.Setenv("FILEES_TEST_RA_UPDATE_BATCHES", "1")
	trace := filepath.Join(t.TempDir(), "trace")
	t.Setenv("FILEES_TEST_RA_TRACE", trace)
	return c, t.TempDir(), trace
}

func updateBatchTrace(t *testing.T, trace string) [][]string {
	t.Helper()
	data, err := os.ReadFile(trace)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var batches [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var args []string
		if err := json.Unmarshal([]byte(line), &args); err != nil {
			t.Fatal(err)
		}
		if len(args) == 0 || args[0] != "update" {
			continue
		}
		for i, arg := range args {
			if arg == "--" {
				if !strings.Contains(strings.Join(args[:i], " "), "--depth empty") || strings.Contains(strings.Join(args[:i], " "), "--parents") {
					t.Fatalf("update changed scope: %q", args)
				}
				batches = append(batches, args[i+1:])
				break
			}
		}
	}
	return batches
}

func TestNativeUpdateDepthEmptyBatchesPathsAndReceipts(t *testing.T) {
	for _, count := range []int{0, 1, 512, 513, 1200} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			c, wc, trace := updateBatchFixture(t)
			paths := make([]string, count)
			for i := range paths {
				paths[i] = fmt.Sprintf("d%04d", i)
			}
			out, err := c.nativeUpdate(t.Context(), wc, paths, true)
			if err != nil {
				t.Fatal(err)
			}
			batches := updateBatchTrace(t, trace)
			if count == 0 {
				if len(batches) != 0 || out != "" {
					t.Fatal("empty selection updated WC", batches, out)
				}
				return
			}
			var got []string
			for _, batch := range batches {
				if len(batch) == 0 || len(batch) > nativePathBatch {
					t.Fatalf("invalid batch size: %d", len(batch))
				}
				got = append(got, batch...)
			}
			if !reflect.DeepEqual(got, paths) || len(batches) != (count+511)/512 {
				t.Fatalf("lost/reordered targets: batches=%d targets=%d", len(batches), len(got))
			}
			changes, valid := UpdateChanges(out)
			conflicts, validConflicts := UpdateConflicts(out)
			var receipt struct{ Revision int }
			json.Unmarshal([]byte(out), &receipt)
			if !valid || !validConflicts || len(changes) != count || len(conflicts) != 0 || receipt.Revision != 7+min(count, 512) {
				t.Fatalf("lost receipt: %s", out)
			}
		})
	}
}

func TestNativeUpdateDepthEmptyBatchesLongUnicodeArguments(t *testing.T) {
	c, wc, trace := updateBatchFixture(t)
	paths := make([]string, 40)
	for i := range paths {
		paths[i] = fmt.Sprintf("%04d-%s", i, strings.Repeat("Zażółć-新-", 20))
	}
	if _, err := c.nativeUpdate(t.Context(), wc, paths, true); err != nil {
		t.Fatal(err)
	}
	batches := updateBatchTrace(t, trace)
	if len(batches) < 2 {
		t.Fatal("argument budget ignored")
	}
	for _, batch := range batches {
		units := 0
		for _, path := range batch {
			units += nativeArgumentUnits(path)
		}
		if units > 12000 {
			t.Fatalf("argument budget exceeded: %d", units)
		}
	}
}

func TestNativeUpdateDepthEmptyLaterFailureRetainsRetry(t *testing.T) {
	for _, mode := range []string{"FAIL", "MALFORMED"} {
		t.Run(mode, func(t *testing.T) {
			c, wc, trace := updateBatchFixture(t)
			paths := make([]string, 1100)
			for i := range paths {
				paths[i] = fmt.Sprintf("d%04d", i)
			}
			t.Setenv("FILEES_TEST_RA_UPDATE_"+mode, paths[512])
			out, err := c.nativeUpdate(t.Context(), wc, paths, true)
			if err == nil || out != "" || len(updateBatchTrace(t, trace)) != 2 {
				t.Fatalf("partial update treated as success or continued: %q %v", out, err)
			}
			t.Setenv("FILEES_TEST_RA_UPDATE_"+mode, "")
			if _, err := c.nativeUpdate(t.Context(), wc, paths, true); err != nil {
				t.Fatalf("retry refused: %v", err)
			}
			if len(updateBatchTrace(t, trace)) != 5 {
				t.Fatal("retry lost selected paths")
			}
		})
	}
}

func TestNativeUpdateDepthEmptyKeepsLaterConflict(t *testing.T) {
	c, wc, _ := updateBatchFixture(t)
	paths := make([]string, 513)
	for i := range paths {
		paths[i] = fmt.Sprintf("d%04d", i)
	}
	t.Setenv("FILEES_TEST_RA_UPDATE_CONFLICT", paths[512])
	out, err := c.nativeUpdate(t.Context(), wc, paths, true)
	if err != nil {
		t.Fatal(err)
	}
	conflicts, ok := UpdateConflicts(out)
	changes, valid := UpdateChanges(out)
	if !ok || !valid || !reflect.DeepEqual(conflicts, []string{paths[512]}) || len(changes) != 512 {
		t.Fatalf("later conflict lost: %s", out)
	}
}

func TestNativeUpdateDepthEmptyValidatesAllBeforeMutation(t *testing.T) {
	for _, invalid := range []string{"../escape", filepath.Join(t.TempDir(), "outside")} {
		c, wc, trace := updateBatchFixture(t)
		paths := make([]string, 513)
		for i := range paths {
			paths[i] = fmt.Sprintf("d%04d", i)
		}
		paths[512] = invalid
		if _, err := c.nativeUpdate(t.Context(), wc, paths, true); err == nil || len(updateBatchTrace(t, trace)) != 0 {
			t.Fatal("invalid later target caused partial mutation", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c, wc, trace := updateBatchFixture(t)
	if _, err := c.nativeUpdate(ctx, wc, []string{"d0000"}, true); err == nil || len(updateBatchTrace(t, trace)) != 0 {
		t.Fatal("cancelled update started", err)
	}
}

func TestNativeUpdateDepthEmptyCancellationStopsLaterBatches(t *testing.T) {
	c, wc, trace := updateBatchFixture(t)
	paths := make([]string, 1100)
	for i := range paths {
		paths[i] = fmt.Sprintf("d%04d", i)
	}
	t.Setenv("FILEES_TEST_RA_UPDATE_WAIT", paths[512])
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		out, err := c.nativeUpdate(ctx, wc, paths, true)
		if out != "" {
			done <- errors.New("cancelled operation returned a success receipt")
			return
		}
		done <- err
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		data, _ := os.ReadFile(trace)
		if strings.Contains(string(data), `"d0512"`) {
			break // The first batch finished; the second is blocked in-flight.
		}
		if time.Now().After(deadline) {
			t.Fatal("second batch did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation cause lost: %v", err)
	}
	if len(updateBatchTrace(t, trace)) != 2 {
		t.Fatal("later batch started after cancellation")
	}
}
