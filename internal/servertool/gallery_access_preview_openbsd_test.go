//go:build filees_gallery_preview && openbsd

package servertool

import (
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Run as a dedicated subprocess: the real checks pledge or permanently
// discard the initial effective UID. No service, SSH or document is touched.
func TestGalleryNativeEntryPreflight(t *testing.T) {
	root, role := os.Getenv("FILEES_A4_FIXTURE"), os.Getenv("FILEES_A4_ROLE")
	if root == "" {
		t.Skip("requires explicit isolated lab")
	}
	if filepath.Dir(root) != "/home/acme" || !strings.HasPrefix(filepath.Base(root), "gallery-a4-lab.") || os.Geteuid() == 0 {
		t.Fatal("invalid fixture")
	}
	const realm = "22222222-2222-4222-8222-222222222222"
	view := filepath.Join(root, "public", "gallery-view")
	if role == "supervisor" {
		if e := sandboxBegin(clientSVNEntryPromises + " unix"); e != nil {
			t.Fatal(e)
		}
		if e := checkGalleryStorage(filepath.Join(root, "private"), view, realm); e != nil {
			t.Fatal(e)
		}
		return
	}
	old := os.Geteuid()
	if role == "split" && old == os.Getuid() {
		t.Fatal("test did not start with split IDs")
	}
	if e := prepareGalleryChild(filepath.Join(root, "reader.json"), realm); e != nil {
		t.Fatal(e)
	}
	if role == "split" {
		if os.Geteuid() == old || unix.Seteuid(old) == nil {
			t.Fatal("writer identity retained or recoverable")
		}
	}
}
