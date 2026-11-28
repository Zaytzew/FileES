//go:build filees_gallery_preview && (linux || openbsd)

package servertool

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"filees/internal/galleryview"
	"filees/pkg/serverconfig"
)

func init() { previewGalleryRecovery = resumeGalleryPublication }

// A4 provisions both roots. Recovery must never create a new empty realm
// or treat absent storage as evidence that a pending change was resolved.
func resumeGalleryPublication(ctx context.Context, c serverconfig.Config) error {
	if c.Gallery == nil || !c.Gallery.Enabled {
		return nil
	}
	realm := c.Activation.GalleryReaderRealm
	if realm == "" || realm != c.Gallery.RealmID {
		return errors.New("invalid Gallery recovery scope")
	}
	for _, path := range []string{c.Activation.Root, c.Repositories.ResultsRoot, c.Activation.ServiceRepository, c.Repositories.Root} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
			return errors.New("invalid Gallery recovery root")
		}
	}
	p := galleryview.Publisher{
		Source:    galleryview.Source{Tool: c.Repositories.EffectiveSVNLookBinary(), Repository: c.Activation.ServiceRepository, ContentRoot: c.Repositories.Root},
		ViewRoot:  filepath.Join(c.Repositories.ResultsRoot, "gallery-view"),
		StateRoot: filepath.Join(c.Activation.Root, "gallery-publication"), ActivationRoot: c.Activation.Root,
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return p.Resume(ctx, realm, nil)
}
