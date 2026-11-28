//go:build filees_gallery_preview && openbsd

package servertool

import (
	"encoding/json"
	"errors"
	"filees/internal/gallerylayout"
	"filees/internal/galleryview"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func init() {
	galleryCanonicalPathTool = galleryview.CanonicalPathTool
	checkGalleryStorage = func(root, view, realm string) error {
		if view == root || strings.HasPrefix(view, root+"/") || strings.HasPrefix(root, view+"/") {
			return errors.New("Gallery media and policy must be separate")
		}
		for _, p := range []string{root, view, filepath.Join(view, realm)} {
			if e := gallerylayout.Local(p); e != nil {
				return e
			}
		}
		return nil
	}
	prepareGalleryChild = func(config, realm string) error {
		// A 4550 _filees-state entry must not pass its effective or saved
		// identity to the Gallery executable. The supervisor remains unchanged.
		uid, gid := os.Getuid(), os.Getgid()
		if uid == 0 || gid == 0 {
			return errors.New("privileged Gallery reader refused")
		}
		if e := unix.Setresgid(gid, gid, gid); e != nil {
			return e
		}
		if e := unix.Setresuid(uid, uid, uid); e != nil {
			return e
		}
		if e := gallerylayout.ReaderConfig(config); e != nil {
			return e
		}
		f, e := os.Open(config)
		if e != nil {
			return e
		}
		defer f.Close()
		var c struct {
			View string `json:"view_root"`
		}
		raw, e := io.ReadAll(io.LimitReader(f, 65537))
		if e != nil || len(raw) > 65536 || json.Unmarshal(raw, &c) != nil {
			return errors.New("invalid Gallery reader configuration")
		}
		return gallerylayout.ReaderAccess(c.View, realm)
	}
}
