//go:build windows && native_svn_probe

package nativesvnprobe

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual RA lock, WC token, work queue and commit. No WC DB
// edits, synthetic work items or operator repair in the user's working copy.
func TestMissingLeafLockAndCommit(t *testing.T) {
	f := newFixture(t, "old.txt")
	const rel = "occupied.txt"
	f.svnPropsetFromFile(t, "svn:needs-lock", "*", rel)
	f.svnRun(t, "commit", "-m", "lock policy", rel)
	rival := f.second(t, "rival")
	p := filepath.Join(f.wc, rel)
	if err := os.Chmod(p, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	got := f.jsonCall(t, true, "lock", "--disposable-wc", f.wc, "-m", "publish delete", "--", rel)
	proof := got["locked"].([]any)[0].(map[string]any)["acquired_lock"].(map[string]any)
	if proof["token"] == "" || proof["comment"] != "publish delete" {
		t.Fatal(proof)
	}
	other := f.jsonCall(t, true, "lock", "--disposable-wc", rival, "--", rel)["locked"].([]any)[0].(map[string]any)
	if other["ok"] != false || other["acquired_lock"] != nil {
		t.Fatal("foreign lock was bypassed", other)
	}
	f.jsonCall(t, true, "delete", "--disposable-wc", f.wc, "--", rel)
	if rev := f.jsonCall(t, true, "commit", "--disposable-wc", f.wc, "-m", "remove", "--", rel)["revision"]; rev != float64(3) {
		t.Fatal("unexpected delete revision", rev)
	}
	if tree := string(f.svnRun(t, "list", f.repoURL)); strings.Contains(tree, rel) || !strings.Contains(tree, "old.txt") {
		t.Fatal(tree)
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatal("missing file recreated", err)
	}
}

func TestMissingLeafReplaysLegacyUnlock(t *testing.T) {
	old := os.Getenv("FILEES_SVN_LEGACY_FLAGS_PROBE")
	if old == "" {
		t.Skip("set FILEES_SVN_LEGACY_FLAGS_PROBE to reproduce the historical failure")
	}
	f := newFixture(t, "old.txt")
	const rel = "occupied.txt"
	f.svnPropsetFromFile(t, "svn:needs-lock", "*", rel)
	f.svnRun(t, "commit", "-m", "lock policy", rel)
	got := f.jsonCall(t, true, "lock", "--disposable-wc", f.wc, "-m", "legacy release", "--", rel)
	token := got["locked"].([]any)[0].(map[string]any)["acquired_lock"].(map[string]any)["token"].(string)
	if err := os.Remove(filepath.Join(f.wc, rel)); err != nil {
		t.Fatal(err)
	}
	legacy := f
	legacy.probe = old
	legacy.stdinCall(t, append([]byte(token), 0), false, "unlock", "--disposable-wc", f.wc, "--token-stdin", "--", rel)
	out, err := execute(t, f.wc, old, "cleanup", "--disposable-wc", f.wc)
	if err == nil || !strings.Contains(string(out), "sync-file-flags") {
		t.Fatalf("not a stranded flags item: %v %s", err, out)
	}
	// Same first action as policy-change recovery: the original token, no
	// unconditional cleanup. Verify the real WC failure is one we handle.
	cmd := exec.CommandContext(t.Context(), f.probe, "unlock", "--disposable-wc", f.wc, "--token-stdin", "--", rel)
	cmd.Stdin = bytes.NewReader(append([]byte(token), 0))
	reply, initialErr := cmd.Output()
	var diagnosis struct {
		OK     bool
		Errors []struct{ Code int }
	}
	if err := json.Unmarshal(reply, &diagnosis); err != nil {
		t.Fatal(err)
	}
	if initialErr != nil {
		recognized := false
		for _, e := range diagnosis.Errors {
			recognized = recognized || e.Code == 155004 || e.Code == 155037 || e.Code == 155009
		}
		if diagnosis.OK || !recognized {
			t.Fatalf("unhandled native WC failure: %s", reply)
		}
	} else if !diagnosis.OK {
		t.Fatal("missing native success receipt")
	}
	f.jsonCall(t, true, "cleanup", "--disposable-wc", f.wc)
	released := f.stdinCall(t, append([]byte(token), 0), true, "unlock", "--disposable-wc", f.wc, "--token-stdin", "--", rel)["released_lock"].(map[string]any)
	if released["token"] != token || released["state"] != "not-held" {
		t.Fatal("lost or substituted release receipt", released)
	}
	if _, err := os.Lstat(filepath.Join(f.wc, rel)); !os.IsNotExist(err) {
		t.Fatal("legacy replay recreated file", err)
	}
	f.jsonCall(t, true, "lock", "--disposable-wc", f.wc, "-m", "authorize again", "--", rel)
	f.jsonCall(t, true, "delete", "--disposable-wc", f.wc, "--", rel)
	if rev := f.jsonCall(t, true, "commit", "--disposable-wc", f.wc, "-m", "remove", "--", rel)["revision"]; rev != float64(3) {
		t.Fatal(rev)
	}
}

func TestMissingLeafStillRejectsMissingParent(t *testing.T) {
	f := newFixture(t, "old.txt")
	const rel = "folder/drawing.dwg"
	write(t, filepath.Join(f.wc, rel), "drawing")
	f.svnRun(t, "add", "--", rel)
	f.svnPropsetFromFile(t, "svn:needs-lock", "*", rel)
	f.svnRun(t, "commit", "-m", "nested", rel)
	rename(t, filepath.Join(f.wc, "folder"), filepath.Join(f.wc, "displaced"))
	out, err := execute(t, f.wc, f.probe, "lock", "--disposable-wc", f.wc, "--", rel)
	if err == nil || strings.Contains(string(out), "\"acquired_lock\"") {
		t.Fatalf("missing parent accepted: %s", out)
	}
}
