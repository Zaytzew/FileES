//go:build filees_gallery_preview && (linux || openbsd)

package servertool

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"filees/internal/galleryview"
	"filees/pkg/activation"
	"filees/pkg/serverconfig"
	"github.com/google/uuid"
)

func TestGalleryRecoveryInServer(t *testing.T) {
	const child = "FILEES_TEST_GALLERY_POLICY_RECOVER"
	if path := os.Getenv(child); path != "" {
		os.Exit(RunOperation([]string{"-config", path, "recover"}, os.Stdout, os.Stderr))
	}
	f := newS3WorkerFixture(t, "gallery-restart@example.test")
	c, e := serverconfig.LoadFor(f.configPath, serverconfig.SecretActivation)
	if e != nil {
		t.Fatal(e)
	}
	m, e := activation.New(c.Activation, nil)
	if e != nil {
		t.Fatal(e)
	}
	owner := (&realmRemovalE2EFixture{now: time.Now().UTC(), manager: m}).activate(t, uuid.NewString())
	base := filepath.Dir(f.configPath)
	results := filepath.Join(base, "repo-results")
	pub := filepath.Join(results, "gallery-view", owner.RealmID)
	for _, dir := range []string{pub, filepath.Join(base, "repos"), filepath.Join(c.Activation.Root, "gallery-publication")} {
		if e = os.MkdirAll(dir, 0700); e != nil {
			t.Fatal(e)
		}
	}
	raw, e := os.ReadFile(f.configPath)
	if e != nil {
		t.Fatal(e)
	}
	var cfg map[string]any
	if e = json.Unmarshal(raw, &cfg); e != nil {
		t.Fatal(e)
	}
	cfg["gallery"] = map[string]any{"enabled": true, "realm_id": owner.RealmID, "max_cut": "1m"}
	r := cfg["repositories"].(map[string]any)
	r["root"] = filepath.Join(base, "repos")
	r["results_root"] = results
	for key, name := range map[string]string{"svnadmin_binary": "svnadmin", "svnlook_binary": "svnlook"} {
		path, e := exec.LookPath(name)
		if e != nil {
			t.Fatal(e)
		}
		r[key] = path
	}
	r["data_authz_file"] = filepath.Join(c.Activation.Root, "data.authz")
	raw, e = json.Marshal(cfg)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(f.configPath, raw, 0600); e != nil {
		t.Fatal(e)
	}
	head := func() int64 {
		b, e := exec.Command("svnlook", "youngest", c.Activation.ServiceRepository).Output()
		if e != nil {
			t.Fatal(e)
		}
		n, e := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if e != nil {
			t.Fatal(e)
		}
		return n
	}
	rev := head()
	set := func(ch galleryview.Change) {
		b, _, e := galleryview.Fence(owner.RealmID, rev, []galleryview.Change{ch})
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(pub, "policy.fence"), b, 0640); e != nil {
			t.Fatal(e)
		}
	}
	run := func(want int) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestGalleryRecoveryInServer$")
		cmd.Env = append(os.Environ(), child+"="+f.configPath)
		b, e := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("recover: %v %s; want %d", e, b, want)
		}
	}
	run(ExitOK) // first start must publish a real empty gallery
	initial, e := os.ReadFile(filepath.Join(pub, "view.json"))
	if e != nil {
		t.Fatal(e)
	}
	run(ExitOK)
	idle, e := os.ReadFile(filepath.Join(pub, "view.json"))
	if e != nil || string(initial) != string(idle) {
		t.Fatal("idle recovery changed view", e)
	}
	set(galleryview.Change{ID: uuid.NewString(), State: "committed", Revision: rev})
	normalRequest := func() {
		t.Helper()
		if _, err := (guiBlobProcessTransport{config: f.configPath, client: owner.ClientID}).GUIBlob(t.Context(), "lab", nil); err != nil {
			t.Fatal(err)
		}
	}
	normalRequest() // ordinary IPC ticket starts a worker, no recovery command
	if _, e = os.Stat(filepath.Join(pub, "policy.fence")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("not reconciled", e)
	}
	var v struct {
		Realm    string `json:"realm_id"`
		Revision int64  `json:"source_rev"`
		Own      []json.RawMessage
	}
	raw, e = os.ReadFile(filepath.Join(pub, "view.json"))
	if e != nil || json.Unmarshal(raw, &v) != nil || v.Realm != owner.RealmID || v.Revision < rev || v.Own == nil || len(v.Own) != 0 {
		t.Fatal("not a current empty gallery", string(raw), e)
	}
	set(galleryview.Change{ID: uuid.NewString(), State: "pending"})
	normalRequest() // uncertainty in Gallery must not stop unrelated tickets
	run(ExitTempFail)
	if _, e = os.Stat(filepath.Join(pub, "policy.fence")); e != nil {
		t.Fatal("lost pending", e)
	}
}
