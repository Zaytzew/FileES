package v1

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

type GalleryDeclaration struct {
	RepoID   string `json:"repo_id"`
	Prefix   string `json:"prefix"`
	Galerize bool   `json:"galerize"`
	Shared   bool   `json:"shared"`
}

// Flags must be present even when false. Reject aliases and duplicate keys:
// there must be exactly one interpretation of a policy ticket.
func ParseGalleryDeclaration(raw []byte) (GalleryDeclaration, error) {
	var p GalleryDeclaration
	bad := errors.New("invalid gallery declaration")
	if !utf8.Valid(raw) {
		return p, bad
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	t, e := d.Token()
	if e != nil || t != json.Delim('{') {
		return p, bad
	}
	seen := map[string]bool{}
	for d.More() {
		k, e := d.Token()
		name, ok := k.(string)
		if e != nil || !ok || seen[name] {
			return p, bad
		}
		seen[name] = true
		val, e := d.Token()
		if e != nil {
			return p, bad
		}
		switch name {
		case "repo_id":
			p.RepoID, ok = val.(string)
		case "prefix":
			p.Prefix, ok = val.(string)
		case "galerize":
			p.Galerize, ok = val.(bool)
		case "shared":
			p.Shared, ok = val.(bool)
		default:
			return p, bad
		}
		if !ok {
			return p, bad
		}
	}
	if t, e = d.Token(); e != nil || t != json.Delim('}') || len(seen) != 4 {
		return p, bad
	}
	if _, e = d.Token(); e != io.EOF {
		return p, bad
	}
	u, e := uuid.Parse(p.RepoID)
	s := p.Prefix
	if e != nil || u == uuid.Nil || u.String() != p.RepoID || len(s) > 4096 || strings.Contains(s, "\\") || strings.IndexFunc(s, unicode.IsControl) >= 0 || (s != "" && (s == "." || s == ".." || strings.HasPrefix(s, "../") || path.IsAbs(s) || path.Clean(s) != s)) {
		return p, bad
	}
	return p, nil
}
