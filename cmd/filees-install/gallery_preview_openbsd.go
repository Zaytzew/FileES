//go:build filees_gallery_preview && openbsd

package main

import (
	"errors"
	"filees/internal/gallerylayout"
	"filees/pkg/serverconfig"
	"os"
	"os/user"
	"strconv"
)

func init() { prepareGalleryView = prepareOpenBSDGallery }
func prepareOpenBSDGallery() error {
	if os.Geteuid() != 0 {
		return errors.New("Gallery directory preparation requires the administrator")
	}
	c, e := serverconfig.LoadFor("/etc/filees/server.json", 0)
	if e != nil {
		return e
	}
	if c.Gallery == nil || !c.Gallery.Enabled || c.Activation.GalleryReaderRealm == "" || c.Activation.GalleryReaderRealm != c.Gallery.RealmID {
		return errors.New("no eligible Gallery preview realm configured")
	}
	view, e := c.GalleryViewRoot()
	if e != nil {
		return e
	}
	w, e := user.Lookup("_filees-state")
	if e != nil {
		return e
	}
	g, e := user.LookupGroup("_filees-gallery")
	if e != nil {
		return e
	}
	uid, e := strconv.Atoi(w.Uid)
	if e != nil {
		return e
	}
	gid, e := strconv.Atoi(g.Gid)
	if e != nil {
		return e
	}
	return gallerylayout.Prepare(view, c.Activation.Root, c.Gallery.RealmID, uid, gid, 0)
}
