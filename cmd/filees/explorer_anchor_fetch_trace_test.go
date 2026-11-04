//go:build !nocfapi

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filees/pkg/client"
	"filees/pkg/privatefile"
	"filees/pkg/talk"
)

func traceTestCollector(t *testing.T) (*anchorFetchTrace, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	c := newAnchorFetchTrace(ctx, filepath.Join(t.TempDir(), "trace"), func(err error) { t.Errorf("trace: %v", err) })
	stop := func() {
		cancel()
		select {
		case <-c.done:
		case <-time.After(3 * time.Second):
			t.Fatal("trace did not finish")
		}
	}
	t.Cleanup(stop)
	return c, stop
}
func traceTestRows(t *testing.T, c *anchorFetchTrace) []fetchTraceRecord {
	t.Helper()
	files, err := os.ReadDir(c.directory)
	if err != nil {
		t.Fatal(err)
	}
	var rows []fetchTraceRecord
	for _, file := range files {
		path := filepath.Join(c.directory, file.Name())
		if err := privatefile.Verify(path); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s := bufio.NewScanner(f)
		for s.Scan() {
			var r fetchTraceRecord
			if err := json.Unmarshal(s.Bytes(), &r); err != nil {
				t.Fatal(err)
			}
			rows = append(rows, r)
		}
		f.Close()
		if err := s.Err(); err != nil {
			t.Fatal(err)
		}
	}
	return rows
}

func TestFetchTracePrivateCorrelatedAndNoDocumentPaths(t *testing.T) {
	c, stop := traceTestCollector(t)
	s := c.connection(filepath.Join(t.TempDir(), "SECRET_ROOT"))
	s.pid.Store(77)
	ctx := s.request(t.Context(), anchorFetch{id: "7", identity: "SECRET_DOCUMENT.dwg", process: `C:\Windows\System32\SearchIndexer.exe`})
	done := fetchTraceSpan(ctx, "cache_wait")
	done(nil)
	n := fetchNativeTrace{Schema: "filees.cfapi-fetch-native/v1", Phase: "request", ID: 7, AtMS: time.Now().UnixMilli(), ProviderPID: 77, RequesterPID: 42, CallbackTID: 66, FileID: "0000000000000042", RequestKey: "0000000000000001", TransferKey: "0000000000000002"}
	raw, _ := json.Marshal(n)
	s.native(string(raw))
	n.Phase = "ready"
	n.ID = 0
	raw, _ = json.Marshal(n)
	s.native(string(raw))
	if !s.nativeReady.Load() {
		t.Fatal("lost native readiness")
	}
	stop()
	rows := traceTestRows(t, c)
	var request, native bool
	for _, r := range rows {
		all, _ := json.Marshal(r)
		if strings.Contains(string(all), "SECRET_") || strings.Contains(string(all), `C:\\Windows`) {
			t.Fatalf("path leak: %s", all)
		}
		if r.Phase == "request_received" {
			request = r.Program == "SearchIndexer.exe" && r.Token == s.token("7")
		}
		if r.Source == "native" && r.Phase == "request" {
			native = r.Native.RequesterPID == 42 && r.Token == s.token("7")
		}
	}
	if !request || !native {
		t.Fatal("missing correlated records", request, native)
	}
}

func TestTreeTraceTokensAndScope(t *testing.T) {
	c, stop := traceTestCollector(t)
	m := &anchorManager{}
	m.fetchDiagnostics.Store(c)
	t.Setenv("FILEES_CFAPI_TRACE_REPO", "selected")
	if m.fetchSession(t.TempDir(), "other") != nil || m.fetchSession(t.TempDir()) != nil {
		t.Fatal("diagnostic repository scope ignored")
	}
	s := m.fetchSession(t.TempDir(), "selected")
	if s == nil {
		t.Fatal("selected diagnostic connection absent")
	}
	s.pid.Store(77)
	n := fetchNativeTrace{Schema: "filees.cfapi-fetch-native/v1", Phase: "tree_disposition_begin", Operation: "state-123", AtMS: time.Now().UnixMilli(), ProviderPID: 77, CallbackTID: 66, FileID: "0000000000000042", RequestKey: "0000000000000000", TransferKey: "0000000000000000"}
	raw, _ := json.Marshal(n)
	s.native(string(raw))
	for _, token := range []string{"SECRET_PATH.dwg", "state-0", "state-01", "state-+1", "state-18446744073709551616", "state-1\nSECRET"} {
		n.Operation = token
		raw, _ = json.Marshal(n)
		s.native(string(raw))
	}
	if c.dropped.Load() != 6 {
		t.Fatal("malformed trace token accepted", c.dropped.Load())
	}
	stop()
	matched := 0
	for _, r := range traceTestRows(t, c) {
		if r.Native != nil {
			matched++
			if r.Native.Operation != "state-123" || r.Token != s.token("state-123") || r.Native.CallbackTID != 66 {
				t.Fatalf("uncorrelated metadata: %+v", r)
			}
		}
		encoded, _ := json.Marshal(r)
		if strings.Contains(string(encoded), "SECRET") {
			t.Fatal("diagnostic path leak")
		}
	}
	if matched != 1 {
		t.Fatal("native trace count", matched)
	}
}

func TestFetchAdmissionClassificationAndBridge(t *testing.T) {
	for _, tc := range []struct {
		program  string
		approved bool
		want     string
	}{
		{"okular.exe", false, "demand"},
		{"bricscad.exe", false, "demand"},
		{"explorer.exe", false, "demand"},
		{"SearchIndexer.exe", false, "background"},
		{"SEARCHPROTOCOLHOST.EXE", false, "background"},
		{"SearchFilterHost.exe", false, "background"},
		{"dllhost.exe", false, "background"},
		{"svchost.exe", false, "background"},
		{"filees-cfapi.exe", false, "background"},
		{"okular.exe", true, "background"},
		{"", false, "background"},
	} {
		t.Run(tc.program+tc.want, func(t *testing.T) {
			c, stop := traceTestCollector(t)
			s := c.connection(t.TempDir())
			process := ""
			if tc.program != "" {
				process = filepath.Join(t.TempDir(), tc.program)
			}
			guard := newAnchorGuard(talk.Logger{})
			if tc.approved {
				defer guard.authorize(process, "document")()
			}
			called := make(chan struct{}, 1)
			helper, _ := runAnchorBridge(t, &anchorBridge{guard: guard, trace: s, materialize: func(ctx context.Context, identity string) (string, int64, error) {
				if ctx.Err() != nil || identity != "document" {
					t.Error("lost request")
				}
				called <- struct{}{}
				return filepath.Join(t.TempDir(), "payload"), 7, nil
			}})
			_, err := io.WriteString(helper.toDaemon, "fetch\t7\t0\t200\tdocument\t"+process+"\n")
			if err != nil {
				t.Fatal(err)
			}
			if got := helper.answer(t); got[0] != "ok" {
				t.Fatal(got)
			}
			<-called
			stop()
			var admission string
			for _, row := range traceTestRows(t, c) {
				if row.Phase == "admission" {
					admission = row.Outcome
				}
			}
			if admission != tc.want {
				t.Fatalf("admission=%s want=%s", admission, tc.want)
			}
		})
	}
	for _, process := range []string{"okular.exe", "?", "", filepath.Join(t.TempDir(), "bad\t.exe")} {
		if anchorDemandFetch(process, anchorApproval{}) {
			t.Fatalf("promoted unknown requester %q", process)
		}
	}
	if !anchorDemandFetch(`\Device\HarddiskVolume3\Apps\okular.exe`, anchorApproval{}) {
		t.Fatal("NT process path lost demand priority")
	}
	for _, process := range []string{`\Device\HarddiskVolume3\Windows\SearchIndexer.exe`, `\Device\HarddiskVolume3\FileES\filees-cfapi.exe`, "UNKNOWN"} {
		if anchorDemandFetch(process, anchorApproval{}) {
			t.Fatalf("background NT requester promoted: %q", process)
		}
	}
}

func TestFetchTraceBackpressureNeverBlocksBridge(t *testing.T) {
	c := &anchorFetchTrace{events: make(chan fetchTraceRecord, 1), commands: make(chan client.NativeCommandTrace, 1)}
	s := c.connection(t.TempDir())
	helper, _ := runAnchorBridge(t, &anchorBridge{trace: s, materialize: func(context.Context, string) (string, int64, error) {
		return filepath.Join(t.TempDir(), "synthetic"), 1, nil
	}})
	started := time.Now()
	for range 10000 {
		c.emit(fetchTraceRecord{Phase: "request_received"})
	}
	if _, err := io.WriteString(helper.toDaemon, "fetch\t7\t0\t4096\tSECRET_DOCUMENT\tC:\\Windows\\SearchIndexer.exe\n"); err != nil {
		t.Fatal(err)
	}
	if got := helper.answer(t); got[0] != "ok" {
		t.Fatal(got)
	}
	if time.Since(started) > time.Second || c.dropped.Load() == 0 {
		t.Fatal("trace delayed callback")
	}
}

func TestFetchTraceQuotaAndExplicitTruncation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := &anchorFetchTrace{session: "quota", directory: filepath.Join(t.TempDir(), "trace"), events: make(chan fetchTraceRecord, 256), commands: make(chan client.NativeCommandTrace, 1), done: make(chan struct{}), fileLimit: 6000, fileCount: 2}
	go c.run(ctx)
	for range 160 {
		c.emit(fetchTraceRecord{Phase: "request_received", Program: strings.Repeat("x", 120)})
	}
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
		t.Fatal("quota not enforced")
	}
	files, _ := os.ReadDir(c.directory)
	if len(files) > 2 {
		t.Fatal("file bound lost")
	}
	var truncated bool
	for _, r := range traceTestRows(t, c) {
		truncated = truncated || r.Outcome == "size_limit_incomplete"
	}
	for _, file := range files {
		info, _ := file.Info()
		if info.Size() > 6000 {
			t.Fatal("byte bound lost", info.Size())
		}
	}
	if !truncated {
		t.Fatal("silent truncation")
	}
}

func TestFetchTraceInvalidNativeAndOldHelperAreIncomplete(t *testing.T) {
	c, stop := traceTestCollector(t)
	s := c.connection(t.TempDir())
	s.pid.Store(7)
	s.native(`{"schema":"wrong","phase":"request","path":"SECRET_DOCUMENT"}`)
	s.event("connection_end", "native_not_observed_incomplete", "")
	stop()
	if c.dropped.Load() == 0 || s.nativeReady.Load() {
		t.Fatal("invalid evidence accepted")
	}
	var incomplete bool
	for _, r := range traceTestRows(t, c) {
		if r.Outcome == "native_not_observed_incomplete" {
			incomplete = true
		}
		if strings.Contains(r.File, "SECRET") {
			t.Fatal("leak")
		}
	}
	if !incomplete {
		t.Fatal("old helper hidden")
	}
}

func TestFetchTraceOverlappingCollectorsShareDiskBound(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	directory := filepath.Join(t.TempDir(), "trace")
	if err := privatefile.EnsureDir(directory); err != nil {
		t.Fatal(err)
	}
	var collectors []*anchorFetchTrace
	for range 8 {
		c := &anchorFetchTrace{session: "overlap", directory: directory, events: make(chan fetchTraceRecord, 256), commands: make(chan client.NativeCommandTrace, 1), done: make(chan struct{}), fileLimit: 6000, fileCount: 4}
		for range 160 {
			c.emit(fetchTraceRecord{Phase: "request_received", Program: strings.Repeat("x", 120)})
		}
		collectors = append(collectors, c)
		go c.run(ctx)
	}
	for _, c := range collectors {
		select {
		case <-c.done:
		case <-time.After(5 * time.Second):
			t.Fatal("overlapping capture blocked")
		}
	}
	files, err := os.ReadDir(directory)
	if err != nil || len(files) == 0 || len(files) > 4 {
		t.Fatal("overlapping captures exceeded retention", len(files), err)
	}
	for _, file := range files {
		info, err := file.Info()
		if err != nil || info.Size() > 6000 {
			t.Fatal("overlapping captures exceeded byte bound", info, err)
		}
	}
}

func TestFetchTraceCacheWaitIsSeparateFromOwnerLoad(t *testing.T) {
	c, stop := traceTestCollector(t)
	s := c.connection(t.TempDir())
	cache := &anchorFetchCache{}
	defer cache.close()
	path := filepath.Join(t.TempDir(), "synthetic")
	if err := os.WriteFile(path, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var wg sync.WaitGroup
	wg.Add(2)
	owner := s.request(t.Context(), anchorFetch{id: "1", identity: "document"})
	follower := s.request(t.Context(), anchorFetch{id: "2", identity: "document"})
	go func() {
		defer wg.Done()
		_, _ = cache.get(owner, anchorFetchKey{identity: "same", revision: 1, size: 9}, func() (string, error) { close(started); <-release; return path, nil })
	}()
	<-started
	go func() {
		defer wg.Done()
		_, _ = cache.get(follower, anchorFetchKey{identity: "same", revision: 1, size: 9}, func() (string, error) { t.Error("second load"); return path, nil })
	}()
	time.Sleep(20 * time.Millisecond)
	unblock()
	wg.Wait()
	stop()
	var loaded, waited bool
	for _, r := range traceTestRows(t, c) {
		loaded = loaded || (r.Phase == "cache_load" && r.Outcome == "ok" && r.Token == s.token("1"))
		waited = waited || (r.Phase == "cache_wait" && r.Outcome == "ok" && r.Token == s.token("2"))
	}
	if !loaded || !waited {
		t.Fatal("cache attribution lost", loaded, waited)
	}
}

func TestFetchTraceCannotOverwriteExistingFilesOrFollowDirectorySymlink(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "existing")
	if err := privatefile.EnsureDir(target); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two", "three", "four"} {
		if err := os.WriteFile(filepath.Join(target, name), []byte("preserve"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c := &anchorFetchTrace{directory: target, fileCount: 4}
	if err := c.write(t.Context()); err == nil {
		t.Fatal("overwrote full retention")
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Log("symlink unavailable", err)
		return
	}
	c.directory = link
	if err := c.write(t.Context()); err == nil {
		t.Fatal("followed symlink")
	}
	for _, name := range []string{"one", "two", "three", "four"} {
		raw, _ := os.ReadFile(filepath.Join(target, name))
		if string(raw) != "preserve" {
			t.Fatal("existing data changed")
		}
	}
}
