//go:build filees_gallery_preview && (linux || openbsd)

package servertool

// The OpenBSD preview registers its native filesystem preflight at startup.
var checkGalleryStorage = func(root, view, realm string) error { return nil }
