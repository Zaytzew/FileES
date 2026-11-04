//go:build windows && native_cfapi_probe && !nocfapi

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"filees/pkg/client"
	"filees/pkg/talk"
	"golang.org/x/sys/windows"
)

// Real, isolated deletion through the daemon bridge; trace must not grant
// hydration, change gate results or leak the synthetic document path.
func TestTreeTraceNativeDeletion(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprint("trace=", enabled), func(t *testing.T) { testTreeTraceNativeDeletion(t, enabled) })
	}
}

func testTreeTraceNativeDeletion(t *testing.T, enabled bool) {
	helper := probeTool(t, "FILEES_CFAPI")
	root := t.TempDir()
	m := &anchorManager{helper: helper}
	if a, e := m.call(t.Context(), "", "register", "--root", root, "--identity", "tree-trace-isolated"); e != nil || !a.OK {
		t.Fatal(a, e)
	}
	t.Cleanup(func() {
		if a, e := m.call(context.Background(), "", "unregister", "--root", root); e != nil || !a.OK {
			t.Error(a, e)
		}
	})
	var seed strings.Builder
	for i := 0; i < 140; i++ {
		fmt.Fprintf(&seed, "f\t204800\tSECRET_%03d.jpg\tSECRET_%03d.jpg\n", i, i)
	}
	if a, e := m.call(t.Context(), seed.String(), "placeholders", "--root", root); e != nil || !a.OK {
		t.Fatal(a, e)
	}
	trace, stop := traceTestCollector(t)
	session := trace.connection(root)
	if !enabled {
		session = nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	streams, e := startAnchorHelper(ctx, helper, root, session)
	if e != nil {
		t.Fatal(e)
	}
	ready := make(chan struct{})
	bridge := &anchorBridge{root: root, trace: session, log: talk.With("tree-trace-fixture"), guard: newAnchorGuard(talk.Logger{}), onConnected: func(context.Context) { close(ready) }, materialize: func(context.Context, string) (string, int64, error) {
		return "", 0, errors.New("unexpected fixture hydration")
	}}
	ended := make(chan error, 1)
	go func() { ended <- bridge.serve(ctx, streams) }()
	t.Cleanup(func() {
		cancel()
		streams.abort()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Error("provider did not stop")
		}
	})
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for i := 0; i < 140; i++ {
		rel := fmt.Sprintf("SECRET_%03d.jpg", i)
		if e := bridge.connectedCommand(ctx, "tree-set", "tree-set", rel, "f", "204800", rel, rel, "1"); e != nil {
			stop()
			for _, r := range traceTestRows(t, trace) {
				if r.Native != nil {
					t.Logf("native phase=%s token=%s pid=%d tid=%d file=%s hr=%x", r.Phase, r.Native.Operation, r.ProviderPID, r.Native.CallbackTID, r.Native.FileID, r.Native.HR)
				}
			}
			t.Fatalf("delete index%d: %v", i, e)
		}
		if _, e := os.Lstat(filepath.Join(root, rel)); !os.IsNotExist(e) {
			t.Fatal("remote fixture still present", i, e)
		}
	}
	stop()
	phases := map[string]int{}
	for _, r := range traceTestRows(t, trace) {
		if r.Native != nil {
			phases[r.Phase]++
			if r.Phase == "tree_disposition_begin" && r.Token == "" {
				t.Fatal("native command lost correlation")
			}
		}
		raw, _ := json.Marshal(r)
		if bytes.Contains(raw, []byte("SECRET_")) {
			t.Fatal("native document path leaked")
		}
		if r.Phase == "request_received" {
			t.Fatal("metadata deletion hydrated contents")
		}
	}
	for _, phase := range []string{"tree_begin", "tree_open_begin", "tree_guard_acquired", "tree_disposition_begin", "tree_disposition_end", "tree_close_end", "tree_end"} {
		want := 140
		if !enabled {
			want = 0
		}
		if phases[phase] != want {
			t.Fatalf("phase%s=%d, want140", phase, phases[phase])
		}
	}
	t.Logf("trace=%v deleted=140 reentrant_fetch_refused=%d", enabled, phases["fetch_mutation_refused"])
}

func TestFetchTraceNativeRangeSuccessFailureAndCancel(t *testing.T) {
	t.Setenv("FILEES_CFAPI_FETCH_TRACE", "1") // Untraced connections must scrub inherited opt-in.
	for _, mode := range []string{"success", "waiting", "refused", "missing_source", "canceled", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			helper := probeTool(t, "FILEES_CFAPI")
			root := t.TempDir()
			m := &anchorManager{helper: helper}
			if a, e := m.call(t.Context(), "", "register", "--root", root, "--identity", "synthetic-trace-test"); e != nil || !a.OK {
				t.Fatal(a, e)
			}
			t.Cleanup(func() {
				a, e := m.call(context.Background(), "", "unregister", "--root", root)
				if e != nil || !a.OK {
					t.Errorf("unregister: %+v %v", a, e)
				}
			})
			payload := bytes.Repeat([]byte("synthetic trace "), 4096)
			source := filepath.Join(t.TempDir(), "source")
			if e := os.WriteFile(source, payload, 0600); e != nil {
				t.Fatal(e)
			}
			seed := fmt.Sprintf("f\t%d\tfirst.bin\tfirst.bin\n", len(payload))
			if a, e := m.call(t.Context(), seed, "placeholders", "--root", root); e != nil || !a.OK {
				t.Fatal(a, e)
			}
			trace := &anchorFetchTrace{events: make(chan fetchTraceRecord, 256), commands: make(chan client.NativeCommandTrace, 32)}
			session := trace.connection(root)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			nativeSession := session
			if mode == "disabled" {
				nativeSession = nil
			}
			streams, e := startAnchorHelper(ctx, helper, root, nativeSession)
			if e != nil {
				t.Fatal(e)
			}
			ready, started, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once, startedOnce sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			bridge := &anchorBridge{root: root, trace: session, log: talk.With("trace-fixture"), onConnected: func(context.Context) { close(ready) }, materialize: func(ctx context.Context, _ string) (string, int64, error) {
				startedOnce.Do(func() { close(started) })
				select {
				case <-release:
				case <-ctx.Done():
					return "", 0, ctx.Err()
				}
				if mode == "refused" {
					return "", 0, errors.New("synthetic refusal")
				}
				if mode == "missing_source" {
					return source + "-missing", 1, nil
				}
				return source, 1, nil
			}}
			ended := make(chan error, 1)
			go func() { ended <- bridge.serve(ctx, streams) }()
			t.Cleanup(func() {
				unblock()
				cancel()
				streams.abort()
				select {
				case <-ended:
				case <-time.After(5 * time.Second):
					t.Error("provider did not exit")
				}
			})
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			path, e := windows.UTF16PtrFromString(filepath.Join(root, "first.bin"))
			if e != nil {
				t.Fatal(e)
			}
			file, e := windows.CreateFile(path, windows.FILE_READ_ATTRIBUTES|windows.WRITE_DAC, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_OVERLAPPED, 0)
			if e != nil {
				t.Fatal(e)
			}
			defer windows.CloseHandle(file)
			event, e := windows.CreateEvent(nil, 1, 0, nil)
			if e != nil {
				t.Fatal(e)
			}
			defer windows.CloseHandle(event)
			overlap := windows.Overlapped{HEvent: event}
			var read uint32
			hr, _, _ := windows.NewLazySystemDLL("cldapi.dll").NewProc("CfHydratePlaceholder").Call(uintptr(file), 0, uintptr(^uint64(0)), 0, uintptr(unsafe.Pointer(&overlap)))
			if uint32(hr) != 0 && uint32(hr) != 0x800703e5 {
				t.Fatalf("async hydrate: 0x%x", uint32(hr))
			}
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode == "canceled" {
				if e := windows.CancelIoEx(file, &overlap); e != nil && e != windows.ERROR_NOT_FOUND {
					t.Fatal(e)
				}
			}
			if mode == "waiting" {
				time.Sleep(5200 * time.Millisecond)
			}
			unblock()
			if state, e := windows.WaitForSingleObject(event, 5000); e != nil || state != windows.WAIT_OBJECT_0 {
				_ = windows.CancelIoEx(file, &overlap)
				t.Fatal("read did not finish", state, e)
			}
			err := windows.GetOverlappedResult(file, &overlap, &read, false)
			if mode == "success" || mode == "waiting" || mode == "disabled" {
				if err != nil {
					t.Fatal("hydrate failed", err)
				}
				actual, e := os.ReadFile(filepath.Join(root, "first.bin"))
				if e != nil || !bytes.Equal(actual, payload) {
					t.Fatal("data mismatch", e)
				}
			}
			if (mode == "refused" || mode == "missing_source") && err == nil {
				t.Fatal("refused data accepted")
			}
			deadline := time.After(3 * time.Second)
			phases := map[string]bool{}
			var requester uint32
			var nativeToken string
		collect:
			for {
				select {
				case row := <-trace.events:
					phases[row.Phase] = true
					if row.Native != nil && row.Native.Phase == "request" {
						requester = row.Native.RequesterPID
						nativeToken = row.Token
					}
					if phases["fetch_end"] && (mode != "canceled" || phases["cancel"]) {
						break collect
					}
					if mode == "disabled" && phases["pipe_write_end"] {
						break collect
					}
				case <-deadline:
					break collect
				}
			}
			if mode == "disabled" {
				if session.nativeReady.Load() || phases["ready"] || phases["request"] || trace.dropped.Load() != 0 {
					t.Fatal("disabled native trace emitted frames", phases, trace.dropped.Load())
				}
				return
			}
			if !session.nativeReady.Load() || !phases["request"] || !phases["daemon_answer"] || !phases["fetch_end"] || requester != uint32(os.Getpid()) || nativeToken == "" {
				t.Fatalf("incomplete native trace: modes=%s phases=%v requester=%d expected=%d", mode, phases, requester, os.Getpid())
			}
			if (mode == "success" || mode == "waiting" || mode == "missing_source") && (!phases["transfer_begin"] || !phases["transfer_end"]) {
				t.Fatal("missing Windows transfer timing", phases)
			}
			if mode == "canceled" && !phases["cancel"] {
				t.Fatal("missing cancellation", phases)
			}
			if trace.dropped.Load() != 0 {
				t.Fatal("trace parser dropped native frames", trace.dropped.Load())
			}
			if mode == "waiting" && !phases["waiting"] {
				t.Fatal("missing active wait heartbeat")
			}
		})
	}
}
