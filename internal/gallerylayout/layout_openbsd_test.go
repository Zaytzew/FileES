package gallerylayout

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const pilotRealm = "22222222-2222-4222-8222-222222222222"

// Disposable two-account fixture. Never point this at an installed tree.
func TestGalleryLayoutAccounts(t *testing.T) {
	root := os.Getenv("FILEES_A4_FIXTURE")
	role := os.Getenv("FILEES_A4_ROLE")
	if root == "" || role == "" {
		t.Skip("requires explicit native two-account fixture")
	}
	if !canonical(root) || filepath.Dir(root) != "/home/acme" || !strings.HasPrefix(filepath.Base(root), "gallery-a4-lab.") || os.Geteuid() == 0 {
		t.Fatal("not an unprivileged lab fixture")
	}
	pub, act := filepath.Join(root, "public/gallery-view"), filepath.Join(root, "private")
	view := filepath.Join(pub, pilotRealm, "view.json")
	switch role {
	case "writer":
		if e := os.WriteFile(filepath.Join(root, "reader.json"), []byte(`{"view_root":"`+pub+`"}`), 0644); e != nil {
			t.Fatal(e)
		}
		var s unix.Stat_t
		if e := unix.Stat(filepath.Dir(pub), &s); e != nil {
			t.Fatal(e)
		}
		prep := func(realm string) error { return Prepare(pub, act, realm, os.Getuid(), int(s.Gid), os.Getgid()) }
		if e := prep(pilotRealm); e != nil {
			t.Fatal(e)
		}
		if e := prep(pilotRealm); e != nil {
			t.Fatal(e)
		}
		if e := prep("33333333-3333-4333-8333-333333333333"); e == nil {
			t.Fatal("admitted second realm")
		}
		tmp := filepath.Join(filepath.Dir(view), ".new")
		if e := os.WriteFile(tmp, []byte("fixture"), 0600); e != nil {
			t.Fatal(e)
		}
		if e := os.Chmod(tmp, 0640); e != nil {
			t.Fatal(e)
		}
		if e := os.Rename(tmp, view); e != nil {
			t.Fatal(e)
		}
		if e := ReaderAccess(pub, pilotRealm); e == nil {
			t.Fatal("writer admitted as reader")
		}
		if e := os.Chmod(filepath.Dir(view), 0770); e != nil {
			t.Fatal(e)
		}
		if e := prep(pilotRealm); e == nil {
			t.Fatal("adopted unsafe existing directory")
		}
		if e := os.Chmod(filepath.Dir(view), 0750); e != nil {
			t.Fatal(e)
		}
	case "reader":
		if e := ReaderAccess(pub, pilotRealm); e != nil {
			t.Fatal(e)
		}
		if b, e := os.ReadFile(view); e != nil || string(b) != "fixture" {
			t.Fatal("cannot read published view", e)
		}
		if f, e := os.OpenFile(view, os.O_WRONLY, 0); e == nil {
			f.Close()
			t.Fatal("can change view")
		} else if !errors.Is(e, unix.EACCES) {
			t.Fatal(e)
		}
		if f, e := os.OpenFile(filepath.Join(filepath.Dir(view), "unexpected"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); e == nil {
			f.Close()
			t.Fatal("can replace policy")
		} else if !errors.Is(e, unix.EACCES) {
			t.Fatal(e)
		}
		if _, e := os.ReadDir(filepath.Join(act, "gallery-publication")); !errors.Is(e, unix.EACCES) {
			t.Fatal("private state not isolated", e)
		}
	default:
		t.Fatal("unknown lab role")
	}
}
