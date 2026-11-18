package commit

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filees/pkg/activity"
	"filees/pkg/client"
	"filees/pkg/errcat"
	"filees/pkg/errmap"
	"filees/pkg/talk"
	"filees/pkg/watcher"
)

// Use the real filesystem and SVN repository, including two different file
// bodies. No CFAPI provider or production profile participates in this test.
func TestCaseCollisionPublicationRealSVN(t *testing.T) {
	testCaseCollisionPublication(t, client.New(client.Options{Timeout: 10 * time.Second}))
}

func testCaseCollisionPublication(t *testing.T, cli client.Client) {
	t.Helper()
	for _, bin := range []string{"svn", "svnadmin", "svnmucc", "svnlook"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s unavailable", bin)
		}
	}
	root := t.TempDir()
	if !foldsCase(t, root) {
		t.Skip("requires a case-folding filesystem; case-sensitive deletion has separate coverage")
	}
	run := func(bin string, args ...string) string {
		t.Helper()
		out, err := exec.Command(bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", bin, args, err, out)
		}
		return string(out)
	}
	repo, wc := filepath.Join(root, "repo"), filepath.Join(root, "wc")
	p := filepath.ToSlash(repo)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u := (&url.URL{Scheme: "file", Path: p}).String()
	a, b := filepath.Join(root, "body-a"), filepath.Join(root, "body-b")
	for name, body := range map[string]string{a: "drawing A", b: "different drawing B"} {
		if err := os.WriteFile(name, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const dir = "02_PROJEKT-BUDOWLANY"
	const upper, lower = dir + "/CMP_PZT.dwg", dir + "/cmp_pzt.dwg"
	run("svnadmin", "create", repo)
	run("svnmucc", "-m", "two distinct drawings", "mkdir", u+"/"+dir, "put", a, u+"/"+upper, "put", b, u+"/"+lower, "put", a, u+"/other.txt")
	run("svn", "checkout", u, wc)
	for _, dir := range []string{".filees/state", ".filees/commit_cache"} {
		if err := os.MkdirAll(filepath.Join(wc, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := cli.Status(t.Context(), wc, []string{upper, lower})
	if err != nil {
		t.Fatal(err)
	}
	missing := ""
	for _, row := range rows {
		if row.Item == "missing" {
			missing = filepath.ToSlash(row.Path)
		}
	}
	if missing != upper && missing != lower {
		t.Fatalf("expected case collision, got %+v", rows)
	}
	before, err := os.ReadFile(filepath.Join(wc, filepath.FromSlash(lower)))
	if err != nil {
		t.Fatal(err)
	}
	var journal bytes.Buffer
	recorder := &activityRecorder{}
	var held []bool
	cache := filepath.Join(wc, ".filees", "commit_cache", "cache.json")
	newService := func() *Service {
		return &Service{Cli: cli, RepoURL: u, wc: wc, repoID: "cempkowo-fixture", UUID: "fixture",
			Logger: talk.With("case-collision-test"), ErrSink: errmap.NewSink(&journal, "commit:cempkowo-fixture"),
			Activity: recorder, Rules: Rules{MaxBatchFiles: 100, NewLatency: time.Nanosecond},
			staging: make(map[string]*stageItem), cachePath: cache,
			OnPublicationHeld: func(v bool) { held = append(held, v) }}
	}
	s := newService()
	s.staging[missing] = &stageItem{Rel: missing, Abs: filepath.Join(wc, filepath.FromSlash(missing)), Op: watcher.Deleted, FirstSeen: time.Now().Add(-time.Hour)}
	other := filepath.Join(wc, "other.txt")
	if err := os.WriteFile(other, []byte("unrelated real edit"), 0600); err != nil {
		t.Fatal(err)
	}
	s.staging["other.txt"] = &stageItem{Rel: "other.txt", Abs: other, Op: watcher.Modified, FirstSeen: time.Now().Add(-time.Hour)}
	check := func(s *Service) {
		t.Helper()
		err := s.tryCommit(t.Context(), wc)
		var fault errcat.Fault
		if !errors.As(err, &fault) || fault.Key != "sync.case_collision" || fault.Hint != errcat.HintRequireAction || fault.Details["path"] != missing {
			t.Fatalf("collision was silently accepted or misclassified: %v", err)
		}
		s.recordCommitFailure("fixture", err)
		if s.stagingLen() != 1 {
			t.Fatalf("collision lost: %d", s.stagingLen())
		}
	}
	for range 3 {
		check(s)
	}
	if bytes.Count(journal.Bytes(), []byte("\n")) != 1 || len(held) != 1 || !held[0] {
		t.Fatalf("retry spam or missing HOLD: %s %v", journal.String(), held)
	}
	var entry struct{ TS, Code, Hint, Details string }
	if err := json.Unmarshal(bytes.TrimSpace(journal.Bytes()), &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Code != "SYNC-2028" || entry.Hint != "REQUIRE_ACTION" || !strings.Contains(entry.Details, upper) || !strings.Contains(entry.Details, lower) {
		t.Fatalf("missing actionable paths: %+v", entry)
	}
	last := recorder.entries[len(recorder.entries)-1]
	if last.Stage != activity.Failed || last.Path != missing || last.ErrorID != entry.TS+":"+entry.Code {
		t.Fatalf("journal cannot explain queue item: %+v", last)
	}
	if err := s.saveCacheChecked(); err != nil {
		t.Fatal(err)
	}
	// A normal restart retains the refusal and the publication fence.
	s = newService()
	s.loadCache()
	check(s)
	if got := strings.TrimSpace(run("svnlook", "youngest", repo)); got != "2" {
		t.Fatalf("invented deletion revision %s", got)
	}
	if got := run("svn", "cat", u+"/other.txt"); got != "unrelated real edit" {
		t.Fatalf("unrelated publication blocked: %q", got)
	}
	for name, body := range map[string]string{upper: "drawing A", lower: "different drawing B"} {
		if got := run("svn", "cat", u+"/"+name); got != body {
			t.Fatalf("remote body lost %s: %q", name, got)
		}
	}
	after, err := os.ReadFile(filepath.Join(wc, filepath.FromSlash(lower)))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("local body changed: %v", err)
	}
	// Resolve the fixture's server-side ambiguity explicitly, retaining both
	// bodies. An ordinary subsequent update/reconciliation must end the HOLD.
	run("svnmucc", "-m", "distinct fixture names", "mv", u+"/"+missing, u+"/"+dir+"/distinct.dwg")
	run("svn", "update", wc)
	if err := s.tryCommit(t.Context(), wc); err != nil {
		t.Fatal(err)
	}
	s.publicationSucceeded()
	if s.stagingLen() != 0 {
		t.Fatal("resolved name remains queued")
	}
	if got := strings.TrimSpace(run("svnlook", "youngest", repo)); got != "3" {
		t.Fatal("reconciliation invented a commit", got)
	}
}
