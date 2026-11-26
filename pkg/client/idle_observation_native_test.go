//go:build native_svn_probe && (windows || linux)

package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"filees/internal/svnurl"
)

func TestIdleWriterInfoIsLocalBoundAndRetainsOwner(t *testing.T) {
	root := t.TempDir()
	repo, wc := filepath.Join(root, "repo"), filepath.Join(root, "wc")
	run := func(bin string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v %s", bin, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("svnadmin", "create", repo)
	run("svn", "checkout", svnurl.File(repo), wc)
	url := run("svn", "info", "--show-item", "url", wc)
	uuid := run("svn", "info", "--show-item", "repos-uuid", wc)
	if err := os.Mkdir(filepath.Join(wc, ".filees"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(repo, repo+"-offline"); err != nil {
		t.Fatal(err)
	}
	c := New(Options{NativeSVNPath: os.Getenv("FILEES_SVN_PROBE"), SvnPath: filepath.Join(root, "no-cli")}).(*execClient)
	for _, tc := range []struct {
		u, id string
		r     int64
		want  bool
	}{{url, uuid, 0, true}, {url, "", 0, true}, {url, uuid, 1, false}, {url, "wrong", 0, false}, {"file:///other", uuid, 0, false}} {
		id, ok, err := c.InspectWriterAtHead(t.Context(), wc, tc.u, tc.id, tc.r)
		if err != nil || id != "" || ok != tc.want {
			t.Fatalf("%+v: %q %v %v", tc, id, ok, err)
		}
	}
	record := filepath.Join(wc, ".svn", "filees-native-writer-v1")
	for _, data := range []string{"filees.native-writer/v1\nforeign\n", "corrupt"} {
		if err := os.WriteFile(record, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		id, ok, err := c.InspectWriterAtHead(t.Context(), wc, url, uuid, 0)
		if ok || (data == "corrupt" && err == nil) || (data != "corrupt" && (err != nil || id != "foreign")) {
			t.Fatalf("retained record: %q %v %v", id, ok, err)
		}
		b, readErr := os.ReadFile(record)
		if readErr != nil || string(b) != data {
			t.Fatalf("record changed: %v", readErr)
		}
	}
}
