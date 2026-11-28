//go:build filees_gallery_preview && (linux || openbsd)

package servertool

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"filees/pkg/activation"
	"filees/pkg/serverconfig"
	"golang.org/x/sys/unix"
)

func init() { previewGalleryEntry = runPreviewGallery }

type gallerySSHStream struct{ input, output *os.File }

func (s gallerySSHStream) Read(p []byte) (int, error)  { return s.input.Read(p) }
func (s gallerySSHStream) Write(p []byte) (int, error) { return s.output.Write(p) }
func (s gallerySSHStream) Close() error                { return errors.Join(s.input.Close(), s.output.Close()) }

// Do not inherit sshd's descriptors into the reader. Nonblocking duplicates
// let Close interrupt a relay even if its peer no longer reads or writes.
func galleryPollable(f *os.File) (*os.File, error) {
	fd, e := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 5)
	if e != nil {
		return nil, e
	}
	if e = unix.SetNonblock(fd, true); e != nil {
		unix.Close(fd)
		return nil, e
	}
	return os.NewFile(uintptr(fd), "gallery-ssh-pipe"), nil
}

func runPreviewGallery(c serverconfig.Config, m *activation.Manager, op, client string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if c.Gallery == nil || !c.Gallery.Enabled || !galleryUUID(c.Gallery.RealmID) {
		return ExitUnavailable, nil
	}
	d, e := time.ParseDuration(c.Gallery.MaxCut)
	if e != nil || d <= 0 {
		return ExitConfig, errors.New("gallery.max_cut must be a positive duration")
	}
	f, e := os.Open("/etc/filees/galeria.json")
	if e != nil {
		return ExitConfig, e
	}
	raw, e := io.ReadAll(io.LimitReader(f, 65537))
	f.Close()
	var paths struct {
		Root     string `json:"root"`
		ViewRoot string `json:"view_root"`
	}
	if e != nil || len(raw) > 65536 || json.Unmarshal(raw, &paths) != nil {
		return ExitConfig, errors.New("invalid Gallery configuration")
	}
	view, e := c.GalleryViewRoot()
	if e != nil || paths.ViewRoot != view {
		return ExitConfig, errors.New("Gallery reader and publisher view_root differ")
	}
	if e = checkGalleryStorage(paths.Root, view, c.Gallery.RealmID); e != nil {
		return ExitConfig, e
	}
	if e = checkPreparedGalleryRealm(view, c.Gallery.RealmID); e != nil {
		return ExitConfig, e
	}
	i, ok := stdin.(*os.File)
	o, ok2 := stdout.(*os.File)
	diag, ok3 := stderr.(*os.File)
	if !ok || !ok2 || !ok3 {
		return ExitUnavailable, errors.New("missing Gallery SSH descriptors")
	}
	input, e := galleryPollable(i)
	if e != nil {
		return ExitSoftware, e
	}
	output, e := galleryPollable(o)
	if e != nil {
		input.Close()
		return ExitSoftware, e
	}
	return superviseGalleryReader(context.Background(), c, m, op, client, galleryReaderBinding{c.Gallery.RealmID, paths.Root, d}, gallerySSHStream{input, output}, diag)
}
