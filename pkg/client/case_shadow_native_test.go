//go:build windows && native_svn_probe

package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"filees/internal/svnurl"
	"github.com/google/uuid"
)

func TestReceivedCaseDestinationRequiresUnbrokenHistory(t *testing.T) {
	const source, dest = "design/model.dwg", "design/second.dwg"
	move := HistoryCommit{Revision: 3, Changes: []HistoryChange{
		{Action: "D", Kind: "file", Path: source},
		{Action: "A", Kind: "file", Path: dest, CopyFromPath: source, CopyFromRevision: 2},
	}}
	for _, tc := range []struct {
		name  string
		later HistoryChange
		ok    bool
	}{
		{"unrelated", HistoryChange{Action: "M", Path: "other"}, true},
		{"source reused", HistoryChange{Action: "A", Path: source}, false},
		{"different parent lineage", HistoryChange{Action: "R", Path: "design"}, false},
		{"second successor", HistoryChange{Action: "A", Path: "another", CopyFromPath: source, CopyFromRevision: 2}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := []HistoryCommit{{Revision: 4, Changes: []HistoryChange{tc.later}}, move}
			got, rev, err := receivedCaseDestination(log, source, 2, 4)
			if (err == nil) != tc.ok || tc.ok && (got != dest || rev != 3) {
				t.Fatal(got, rev, err)
			}
		})
	}
	if _, _, err := receivedCaseDestination([]HistoryCommit{move}, source, 2, 4); err == nil {
		t.Fatal("incomplete history accepted")
	}
}

func TestNativeCaseShadowPreservesBothAndRecoversLostReceipt(t *testing.T) {
	for _, scenario := range []string{"normal_completion", "interrupted_after_pinned_update"} {
		t.Run(scenario, func(t *testing.T) { testNativeCaseShadow(t, scenario == "interrupted_after_pinned_update") })
	}
}

func testNativeCaseShadow(t *testing.T, updateAlreadyApplied bool) {
	helper := os.Getenv("FILEES_SVN_PROBE")
	if !filepath.IsAbs(helper) {
		t.Fatal("absolute FILEES_SVN_PROBE required")
	}
	root := t.TempDir()
	repo, wc := filepath.Join(root, "repo"), filepath.Join(root, "wc")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(tool string, args ...string) string {
		t.Helper()
		b, err := exec.CommandContext(t.Context(), nativeFixtureTool(t, tool), args...).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture %s: %v %s", tool, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	must(os.WriteFile(filepath.Join(root, "a"), []byte("first drawing"), 0600))
	must(os.WriteFile(filepath.Join(root, "b"), []byte("different incoming drawing"), 0600))
	run("svnadmin", "create", repo)
	u := svnurl.File(repo)
	run("svnmucc", "-m", "first", "mkdir", u+"/design", "put", filepath.Join(root, "a"), u+"/design/CMP_PZT.dwg")
	run("svn", "checkout", u, wc, "--non-interactive")
	run("svnmucc", "-m", "incoming", "put", filepath.Join(root, "b"), u+"/design/cmp_pzt.dwg")
	run("svn", "update", wc, "--non-interactive")
	must(os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700))
	newClient := func(native string) *execClient {
		return New(Options{NativeSVNPath: native, SvnPath: filepath.Join(root, "not-installed.exe")}).(*execClient)
	}
	c := newClient(helper)
	s := CaseShadowSelection{Move: RemoteTreeMove{
		RootURL: u, UUID: run("svnlook", "uuid", repo), BaseRevision: 2,
		OperationID: uuid.NewString(), Source: "design/cmp_pzt.dwg",
		Destination: "design/cmp_pzt-import.dwg", Message: "Keep both drawings",
	}, Sibling: "design/CMP_PZT.dwg"}
	sibling := filepath.Join(wc, filepath.FromSlash(s.Sibling))
	destination := filepath.Join(wc, filepath.FromSlash(s.Move.Destination))
	must(os.WriteFile(sibling, []byte("first drawing with local changes"), 0600))
	origin, err := c.PlanCaseShadow(t.Context(), wc, s)
	if err != nil || origin != 2 {
		t.Fatal(origin, err)
	}
	changed := s
	changed.Move.UUID = uuid.NewString()
	if _, err := c.PlanCaseShadow(t.Context(), wc, changed); err == nil {
		t.Fatal("wrong repository accepted")
	}
	must(os.WriteFile(destination, []byte("independently created local file"), 0600))
	if _, err := c.PlanCaseShadow(t.Context(), wc, s); err == nil {
		t.Fatal("occupied destination accepted")
	}
	must(os.Remove(destination))
	if err := c.FinishCaseShadow(t.Context(), wc, s, origin); err == nil {
		t.Fatal("no server receipt, but completion succeeded")
	}
	if _, err := c.caseShadow(t.Context(), wc, s, origin, 3); err == nil {
		t.Fatal("premature removal accepted before update")
	}
	proxy, err := os.Executable()
	must(err)
	arm := filepath.Join(root, "fault")
	t.Setenv("FILEES_TEST_FAULT_REAL", helper)
	t.Setenv("FILEES_TEST_FAULT_ARM", arm)
	must(os.WriteFile(arm, []byte("after"), 0600))
	if receipt, err := newClient(proxy).RemoteTreeMove(t.Context(), s.Move); err == nil || receipt != nil {
		t.Fatal("fault did not lose rename reply", receipt, err)
	}
	if _, err := newClient(helper).PlanCaseShadow(t.Context(), wc, s); err == nil {
		t.Fatal("stale plan accepted after server move")
	}
	// Reopen the client; never resend the mutation. One fixture additionally
	// simulates interruption after the pinned update already reached disk.
	if updateAlreadyApplied {
		run("svn", "update", wc, "--non-interactive", "-r", "3")
		must(os.WriteFile(destination, []byte("new edit after update"), 0600))
		if err := newClient(helper).FinishCaseShadow(t.Context(), wc, s, origin); err == nil {
			t.Fatal("changed destination accepted")
		}
		must(os.WriteFile(destination, []byte("different incoming drawing"), 0600))
	}
	if err := newClient(helper).FinishCaseShadow(t.Context(), wc, s, origin-1); err == nil {
		t.Fatal("wrong origin accepted for current conflict")
	}
	must(newClient(helper).FinishCaseShadow(t.Context(), wc, s, origin))
	must(newClient(helper).FinishCaseShadow(t.Context(), wc, s, origin))
	status := run("svn", "status", wc, "--non-interactive")
	if strings.Contains(status, "Tree conflicts") || strings.Contains(status, "cmp_pzt.dwg") ||
		!strings.Contains(status, "CMP_PZT.dwg") {
		t.Fatal("expected only the original local drawing edit:", status)
	}
	for name, want := range map[string]string{
		sibling: "first drawing with local changes", destination: "different incoming drawing",
	} {
		got, err := os.ReadFile(name)
		if err != nil || string(got) != want {
			t.Fatalf("drawing %q changed: %q %v", name, got, err)
		}
	}
	if run("svnlook", "youngest", repo) != "3" {
		t.Fatal("recovery sent a second rename")
	}
}
