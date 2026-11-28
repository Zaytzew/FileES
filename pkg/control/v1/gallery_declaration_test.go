package v1

import (
	"strings"
	"testing"
)

func TestGalleryDeclarationWire(t *testing.T) {
	good := `{"repo_id":"22222222-2222-4222-8222-222222222222","prefix":"","galerize":false,"shared":false}`
	if _, e := ParseGalleryDeclaration([]byte(good)); e != nil {
		t.Fatal(e)
	}
	for _, edit := range [][2]string{{`,"shared":false`, ""}, {`"prefix":""`, `"Prefix":""`}, {`"prefix":""`, `"prefix":"","prefix":"a"`}, {`"prefix":""`, `"prefix":"../a"`}, {`"shared":false`, `"shared":null`}, {`"shared":false`, `"shared":false,"owner":"me"`}} {
		if _, e := ParseGalleryDeclaration([]byte(strings.Replace(good, edit[0], edit[1], 1))); e == nil {
			t.Fatal(edit)
		}
	}
}
