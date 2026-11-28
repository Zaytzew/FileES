package serverconfig

import (
	"path/filepath"
	"testing"
)

func TestGalleryViewRoot(t *testing.T) {
	base := t.TempDir()
	c := Config{Gallery: &GalleryFile{}}
	c.Repositories.ResultsRoot = filepath.Join(base, "results")
	c.Activation.Root = filepath.Join(base, "private")
	root, e := c.GalleryViewRoot()
	if e != nil || root != filepath.Join(base, "results", "gallery-view") {
		t.Fatal(root, e)
	}
	for _, bad := range []string{"gallery-view", filepath.Join(base, "private", "gallery-view"), filepath.Join(base, "results", "archive", "gallery-view"), base} {
		c.Gallery.ViewRoot = bad
		if _, e := c.GalleryViewRoot(); e == nil {
			t.Fatal("unsafe configuration", bad)
		}
	}
	c.Gallery.ViewRoot = filepath.Join(base, "published", "gallery-view")
	if _, e := c.GalleryViewRoot(); e != nil {
		t.Fatal(e)
	}
}
