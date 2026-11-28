//go:build filees_gallery_preview && (linux || openbsd)

package servertool

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"filees/internal/storagewatch"
	"filees/internal/svnurl"
	"filees/pkg/activation"
	"filees/pkg/clientview"
	"filees/pkg/serverconfig"
	"github.com/google/uuid"
)

// Run every command in its own process, including on OpenBSD (pledge/unveil).
func TestGalleryDiscoveryAdminChild(t *testing.T) {
	if p := os.Getenv("FILEES_TEST_GALLERY_DISCOVERY_CONFIG"); p != "" {
		os.Exit(RunOperation([]string{"-config", p, "reconcile-gallery"}, os.Stdout, os.Stderr))
	}
}

func TestExistingGalleryDiscoveryAtomicSwitch(t *testing.T) {
	f := newS3WorkerFixture(t, "gallery-fixture@example.test")
	c, e := serverconfig.LoadFor(f.configPath, serverconfig.SecretActivation)
	if e != nil {
		t.Fatal(e)
	}
	m, e := activation.New(c.Activation, nil)
	if e != nil {
		t.Fatal(e)
	}
	r := realmRemovalE2EFixture{now: time.Now().UTC(), manager: m}
	a := r.activate(t, uuid.NewString())
	b := r.activate(t, uuid.NewString())
	raw, e := os.ReadFile(f.configPath)
	if e != nil {
		t.Fatal(e)
	}
	var cfg map[string]any
	if e = json.Unmarshal(raw, &cfg); e != nil {
		t.Fatal(e)
	}
	set := func(realm string) {
		t.Helper()
		cfg["gallery"] = map[string]any{"enabled": realm != "", "realm_id": realm, "max_cut": "1m"}
		data, e := json.Marshal(cfg)
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(f.configPath, data, 0600); e != nil {
			t.Fatal(e)
		}
	}
	run := func(want int) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestGalleryDiscoveryAdminChild$")
		cmd.Env = append(os.Environ(), "FILEES_TEST_GALLERY_DISCOVERY_CONFIG="+f.configPath)
		out, e := cmd.CombinedOutput()
		if want < 0 {
			if e == nil {
				t.Fatalf("accepted refused operation: %s", out)
			}
			return
		}
		var v struct {
			Count *int `json:"gallery_announcements_updated"`
		}
		if e != nil || json.Unmarshal(out, &v) != nil || v.Count == nil || *v.Count != want {
			t.Fatalf("reconcile: %s, %v; want %d", out, e, want)
		}
	}
	head := func() int {
		t.Helper()
		raw, e := exec.Command("svnlook", "youngest", c.Activation.ServiceRepository).Output()
		if e != nil {
			t.Fatal(e)
		}
		n, e := strconv.Atoi(strings.TrimSpace(string(raw)))
		if e != nil {
			t.Fatal(e)
		}
		return n
	}
	wc := filepath.Join(t.TempDir(), "observer")
	realmRemovalE2ERun(t, c.Activation.SVNBinary, "checkout", svnurl.File(c.Activation.ServiceRepository)+"/clients", wc)
	original := func(id string) []byte {
		t.Helper()
		data, e := os.ReadFile(filepath.Join(wc, id, "view.json"))
		if e != nil {
			t.Fatal(e)
		}
		return data
	}
	va, vb := original(a.ClientID), original(b.ClientID)
	check := func(wantRev int, x, y string) {
		t.Helper()
		realmRemovalE2ERun(t, c.Activation.SVNBinary, "update", wc)
		sa, _, _ := clientview.ObserveGallery(filepath.Join(wc, a.ClientID))
		sb, _, _ := clientview.ObserveGallery(filepath.Join(wc, b.ClientID))
		if n := head(); n != wantRev || sa != x || sb != y || !bytes.Equal(va, original(a.ClientID)) || !bytes.Equal(vb, original(b.ClientID)) {
			t.Fatalf("r%d %s %s; want r%d %s %s and unchanged views", n, sa, sb, wantRev, x, y)
		}
	}
	n := head()
	set(a.RealmID)
	run(1)
	check(n+1, "supported", "unsupported")
	run(0)
	check(n+1, "supported", "unsupported")
	set("invalid")
	run(-1)
	check(n+1, "supported", "unsupported")
	set(uuid.NewString())
	run(-1)
	check(n+1, "supported", "unsupported")
	set(b.RealmID)
	hook := filepath.Join(c.Activation.ServiceRepository, "hooks", "pre-commit")
	if e = os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0700); e != nil {
		t.Fatal(e)
	}
	run(-1)
	check(n+1, "supported", "unsupported")
	if e = os.Remove(hook); e != nil {
		t.Fatal(e)
	}
	run(2)
	check(n+2, "unsupported", "supported")
	set("")
	run(1)
	check(n+3, "unsupported", "unsupported")
	run(0)
	check(n+3, "unsupported", "unsupported")
	// A closed capacity gate refuses a writer even when the server's
	// projection itself is healthy. Leave the isolated gate held.
	set(a.RealmID)
	if e = (storagewatch.Gate{Root: c.Activation.Root}).Hold(); e != nil {
		t.Fatal(e)
	}
	run(-1)
	check(n+3, "unsupported", "unsupported")
}
