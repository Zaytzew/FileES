//go:build filees_gallery_preview && (linux || openbsd)

package servertool

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"filees/internal/galleryview"
	control "filees/pkg/control/v1"
	"filees/pkg/repoworker"
	"filees/pkg/serverconfig"
)

func init() {
	previewGalleryRecovery = resumeGalleryPublication
	previewGalleryTicket = serveGalleryDeclaration
}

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
	p, err := galleryPublisher(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return p.ResumeDeclarations(ctx, realm, c.Repositories.EffectiveSVNMuccBinary())
}

func galleryPublisher(c serverconfig.Config) (galleryview.Publisher, error) {
	root, err := c.GalleryViewRoot()
	if err != nil {
		return galleryview.Publisher{}, err
	}
	if err = checkPreparedGalleryRealm(root, c.Gallery.RealmID); err != nil {
		return galleryview.Publisher{}, err
	}
	return galleryview.Publisher{
		Source:    galleryview.Source{Tool: c.Repositories.EffectiveSVNLookBinary(), Repository: c.Activation.ServiceRepository, ContentRoot: c.Repositories.Root},
		ViewRoot:  root,
		StateRoot: filepath.Join(c.Activation.Root, "gallery-publication"), ActivationRoot: c.Activation.Root,
	}, nil
}

// The installer grants one reader group access to precisely one realm.
// Do not let a configuration edit implicitly create/adopt a second realm.
func checkPreparedGalleryRealm(root, realm string) error {
	f, e := os.Open(root)
	if e != nil {
		return e
	}
	defer f.Close()
	entries, e := f.ReadDir(2)
	if e != nil && !errors.Is(e, io.EOF) {
		return e
	}
	if len(entries) != 1 || !entries[0].IsDir() || entries[0].Name() != realm {
		return errors.New("Gallery view root is not prepared for this single realm")
	}
	return nil
}

func serveGalleryDeclaration(ctx context.Context, c serverconfig.Config, dispatcher repoworker.Dispatcher, client string, t control.Ticket, out io.Writer) error {
	d, err := control.ParseGalleryDeclaration(t.Payload)
	if err != nil {
		return err
	}
	realm := c.Activation.GalleryReaderRealm
	if c.Gallery == nil || !c.Gallery.Enabled || realm == "" || realm != c.Gallery.RealmID || client != t.ClientID {
		return galleryview.ErrDeclarationDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p, err := galleryPublisher(c)
	if err != nil {
		return err
	}
	err = p.SetDeclaration(ctx, c.Repositories.EffectiveSVNMuccBinary(), realm, client, t.OperationID, d, func() error {
		s, e := dispatcher.Resolver.Resolve(client)
		if e != nil || s.ClientID != client || s.RealmID != realm {
			return galleryview.ErrDeclarationDenied
		}
		return dispatcher.Admission.Admit(s, t)
	})
	var result control.Result
	if err == nil {
		result, err = control.NewSuccessResult(t.OperationID, t.RequestID, t.Type, d, time.Now())
	} else {
		code, msg := "GALLERY_UNAVAILABLE", "Gallery declaration could not be confirmed"
		if errors.Is(err, galleryview.ErrDeclarationDenied) {
			code, msg = "GALLERY_DENIED", "Gallery declaration not permitted"
		}
		if errors.Is(err, galleryview.ErrDeclarationAborted) {
			code, msg = "GALLERY_ABORTED", "Previous declaration did not commit"
		}
		result, err = control.NewErrorResult(t.OperationID, t.RequestID, t.Type, control.ErrorBody{Code: code, Message: msg}, time.Now())
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(result)
}
