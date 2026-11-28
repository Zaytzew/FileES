package clientview

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
)

const GalleryFileName = "gallery.json"
const GallerySchema = "filees.client-gallery/v1"
const GalleryReader = "galeria.reader/v1"
const GalleryIndex = "filees.gallery-index/v1"

type GalleryAnnouncement struct {
	Schema string   `json:"schema"`
	Reader []string `json:"reader"`
	Index  []string `json:"index"`
}

// ReaderAnnouncement is the same projection for new and already paired desktops.
func ReaderAnnouncement() GalleryAnnouncement {
	return GalleryAnnouncement{Schema: GallerySchema, Reader: []string{GalleryReader}, Index: []string{}}
}

// ObserveGallery reads only after a successful projection update. It reports
// discovery, never authorization. Return only mutually understood contracts.
func ObserveGallery(dir string) (state string, reader, index []string) {
	path := filepath.Join(dir, GalleryFileName)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if d, e := os.Stat(dir); e == nil && d.IsDir() {
			return "unsupported", nil, nil
		}
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 16384 {
		return "unavailable", nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "unavailable", nil, nil
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 16385))
	var a GalleryAnnouncement
	if err != nil || len(raw) > 16384 || json.Unmarshal(raw, &a) != nil || a.Schema == "" {
		return "unavailable", nil, nil
	}
	if a.Schema != GallerySchema {
		return "unsupported", nil, nil
	}
	if a.Reader == nil || a.Index == nil {
		return "unavailable", nil, nil
	}
	if !slices.Contains(a.Reader, GalleryReader) {
		return "unsupported", nil, nil
	}
	if slices.Contains(a.Index, GalleryIndex) {
		index = []string{GalleryIndex}
	}
	return "supported", []string{GalleryReader}, index
}
