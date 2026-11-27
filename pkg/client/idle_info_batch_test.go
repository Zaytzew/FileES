package client

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"filees/internal/svnurl"
)

func TestIdleBatchBindsEveryReceipt(t *testing.T) {
	var raw map[string]any
	read := func() {
		if err := json.Unmarshal([]byte(`{"rows":[{"wc":"a","info":{"schema":"filees.native-svn/v1","ok":true}},{"wc":"b","info":{"schema":"filees.native-svn/v1","ok":false}}]}`), &raw); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if rows, err := idleInfoRows([]string{"a", "b"}, raw); err != nil || rows[1]["ok"] != false {
		t.Fatal(rows, err)
	}
	for _, corrupt := range []func([]any){
		func(v []any) { raw["rows"] = v[:1] }, func(v []any) { v[0], v[1] = v[1], v[0] },
		func(v []any) { v[1] = v[0] }, func(v []any) { v[0].(map[string]any)["info"] = nil },
		func(v []any) { v[0].(map[string]any)["info"].(map[string]any)["ok"] = "true" },
	} {
		read()
		corrupt(raw["rows"].([]any))
		if _, err := idleInfoRows([]string{"a", "b"}, raw); err == nil {
			t.Fatal("accepted wrong/missing receipt")
		}
	}
}

func TestIdleBatchRealWorkingCopies(t *testing.T) {
	exe := os.Getenv("FILEES_SVN_PROBE")
	if exe == "" || runtime.GOOS != "windows" {
		t.Skip("Windows with staged native helper")
	}
	run := func(bin string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", bin, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	lab := t.TempDir()
	repo := filepath.Join(lab, "repo")
	run("svnadmin", "create", repo)
	url := svnurl.File(repo)
	var roots []string
	var clients []*execClient
	for _, dir := range []string{"A", "B", "Kopia żółta", "D"} {
		wc := filepath.Join(lab, dir)
		run("svn", "checkout", url, wc)
		if err := os.Mkdir(filepath.Join(wc, ".filees"), 0700); err != nil {
			t.Fatal(err)
		}
		roots = append(roots, wc)
		clients = append(clients, New(Options{NativeSVNPath: exe}).(*execClient))
	}
	c := clients[0]
	// Compatibility: an older image has no batch verb. Its ordinary API
	// must still inspect the live WC rather than reusing an earlier receipt.
	uuid := run("svn", "info", "--show-item", "repos-uuid", roots[0])
	url = run("svn", "info", "--show-item", "url", roots[0]) // exact canonical spelling from SVN
	if err := c.nativeRequireFeature(t.Context(), "idle_writer_batch_v1"); err != nil {
		if _, equal, err := c.InspectWriterAtHead(t.Context(), roots[0], url, uuid, 0); err != nil || !equal {
			t.Fatal(equal, err)
		}
		t.Skip("older helper; verified single-root compatibility")
	}
	check := func(paths []string) []map[string]any {
		raw, err := c.nativeCommand(t.Context(), "", 5*time.Second, append([]string{"idle-writer-batch", "--"}, paths...)...)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := idleInfoRows(paths, raw)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	var single, batched time.Duration
	for round := 0; round < 4; round++ {
		var rows []map[string]any
		one := func() []map[string]any {
			start := time.Now()
			defer func() { single += time.Since(start) }()
			var r []map[string]any
			for _, wc := range roots {
				o, e := c.nativeRun(t.Context(), wc, "info", "--wc", wc, "--idle-writer")
				if e != nil {
					t.Fatal(e)
				}
				r = append(r, o)
			}
			return r
		}
		many := func() []map[string]any {
			start := time.Now()
			defer func() { batched += time.Since(start) }()
			return check(roots)
		}
		if round%2 == 0 {
			rows = one()
			if !reflect.DeepEqual(rows, many()) {
				t.Fatal("different observations")
			}
		} else {
			rows = many()
			if !reflect.DeepEqual(rows, one()) {
				t.Fatal("different observations")
			}
		}
	}
	t.Logf("four roots x four rounds: 16 separate starts %s; 4 grouped starts %s (wall)", single, batched)
	// Windows child CPU, not elapsed time or the daemon's CPU. Interleave
	// equal work to avoid counting unrelated processes or cold startup twice.
	childCPU := func(args ...string) time.Duration {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("CPU sample: %v %s", err, out)
		}
		return cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	}
	var before, after time.Duration
	for round := 0; round < 8; round++ {
		measureSingle := func() {
			for _, wc := range roots {
				before += childCPU("info", "--wc", wc, "--idle-writer")
			}
		}
		measureBatch := func() { after += childCPU(append([]string{"idle-writer-batch", "--"}, roots...)...) }
		if round%2 == 0 {
			measureSingle()
			measureBatch()
		} else {
			measureBatch()
			measureSingle()
		}
	}
	t.Logf("same 32 WC reads: child CPU %s single, %s grouped", before, after)
	// An invalid root does not suppress or impersonate the following WC.
	bad := check([]string{filepath.Join(lab, "missing"), roots[1]})
	if bad[0]["ok"] != false || bad[1]["ok"] != true {
		t.Fatal(bad)
	}
	record := filepath.Join(roots[0], ".svn", "filees-native-writer-v1")
	for _, data := range []string{"broken", "filees.native-writer/v1\nforeign-owner\n", ""} {
		if err := os.WriteFile(record, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		rows := check(roots)
		if rows[1]["ok"] != true || rows[1]["commit_id"] != "" {
			t.Fatal("bad sibling contaminated clean WC")
		}
		switch data {
		case "broken":
			if rows[0]["ok"] != false {
				t.Fatal("malformed writer ignored")
			}
		case "":
			if rows[0]["commit_id"] != "" {
				t.Fatal("empty record not observed")
			}
		default:
			if rows[0]["commit_id"] != "foreign-owner" || rows[0]["entries"] != nil {
				t.Fatal("unfinished publication reported clean")
			}
		}
		after, err := os.ReadFile(record)
		if err != nil || string(after) != data {
			t.Fatal("inspection changed writer", err)
		}
	}
	run("svn", "mkdir", "-m", "remote", url+"/new")
	run("svn", "update", roots[1])
	start := make(chan struct{})
	type result struct {
		idx   int
		equal bool
		err   error
	}
	ch := make(chan result, len(roots))
	for i, wc := range roots {
		go func() {
			<-start
			_, eq, e := clients[i].InspectWriterAtHead(t.Context(), wc, url, uuid, 1)
			ch <- result{i, eq, e}
		}()
	}
	close(start)
	for range roots {
		v := <-ch
		if v.err != nil || v.equal != (v.idx == 1) {
			t.Fatal(v)
		}
	}
	// Exercise the actual rendezvous, not just its native verb. No cached
	// result should be returned to a subsequent singleton.
	type grouped struct {
		used bool
		err  error
	}
	evidence := make(chan grouped, len(roots))
	barrier := make(chan struct{})
	for i, wc := range roots {
		go func() {
			<-barrier
			_, used, e := clients[i].tryIdleInfoGroup(t.Context(), wc)
			evidence <- grouped{used, e}
		}()
	}
	close(barrier)
	for range roots {
		v := <-evidence
		if !v.used || v.err != nil {
			t.Fatalf("group not used: %+v", v)
		}
	}
	if _, used, err := c.tryIdleInfoGroup(t.Context(), roots[0]); used || err != nil {
		t.Fatal("singleton reused earlier group", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, eq, e := c.InspectWriterAtHead(cancelled, roots[1], url, uuid, 1); eq || e == nil {
		t.Fatal("cancelled read accepted")
	}
}
