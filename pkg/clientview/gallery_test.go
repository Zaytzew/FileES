package clientview

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestObserveGallery(t *testing.T) {
	for _, tc := range []struct{ raw, state string }{
		{"", "unsupported"},
		{`{"schema":"filees.client-gallery/v1","reader":["galeria.reader/v1"],"index":[],"future":true}`, "supported"},
		{`{"schema":"filees.client-gallery/v1","reader":["future"],"index":[]}`, "unsupported"},
		{`{"schema":"v2","reader":[],"index":[]}`, "unsupported"},
		{"{}", "unavailable"}, {`{"schema":"filees.client-gallery/v1","reader":[]}`, "unavailable"},
		{`{"schema":"v2"}{}`, "unavailable"}, {strings.Repeat(" ", 16385), "unavailable"},
	} {
		dir := t.TempDir()
		if tc.raw != "" {
			if e := os.WriteFile(filepath.Join(dir, GalleryFileName), []byte(tc.raw), 0600); e != nil {
				t.Fatal(e)
			}
		}
		state, r, i := ObserveGallery(dir)
		if state != tc.state || (len(r) == 1) != (state == "supported") || len(i) != 0 {
			t.Fatal(state, tc.state, r, i)
		}
	}
	if state, _, _ := ObserveGallery(filepath.Join(t.TempDir(), "missing")); state != "unavailable" {
		t.Fatal(state)
	}
}
