// Package galleryview produces the owner-only Gallery v1 wire documents.
// The projector reads a pinned SVN revision; the Unix declaration executor
// changes policy and records its decision atomically, without a working copy.
package galleryview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

type own struct {
	RepoID   string   `json:"repo_id"`
	Path     string   `json:"path"`
	Galerize []string `json:"galerize"`
	Shared   []string `json:"shared"`
}
type view struct {
	Schema    string     `json:"schema"`
	Realm     string     `json:"realm_id"`
	Epoch     int64      `json:"epoch"`
	Revision  int64      `json:"source_rev"`
	Generated time.Time  `json:"generated_at"`
	Own       []own      `json:"own"`
	Incoming  []struct{} `json:"incoming"`
}

func id(s string) bool { u, e := uuid.Parse(s); return e == nil && u != uuid.Nil && u.String() == s }
func validPrefix(s string) bool {
	return s == "" || (utf8.ValidString(s) && !strings.Contains(s, "\\") && !path.IsAbs(s) && s != "." && s != ".." && !strings.HasPrefix(s, "../") && path.Clean(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0)
}

type capped struct{ buf bytes.Buffer }

func (b *capped) Write(p []byte) (int, error) {
	if len(p) > (4<<20)-b.buf.Len() {
		return 0, errors.New("gallery policy record or listing too large")
	}
	return b.buf.Write(p)
}

// Repository and Tool are trusted local absolute paths; ContentRoot is the
// server-side SVN repositories.root, not a working copy or a caller's URL.
type Source struct{ Tool, Repository, ContentRoot string }

func (s Source) read(ctx context.Context, rev int64, verb, key string) ([]byte, error) {
	args := []string{verb, "-r", strconv.FormatInt(rev, 10)}
	if verb == "tree" {
		args = append(args, "--full-paths", "-N")
	}
	args = append(args, "--", s.Repository, key)
	cmd := exec.CommandContext(ctx, s.Tool, args...)
	cmd.Env = []string{"LC_CTYPE=C.UTF-8"}
	var out capped
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("gallery policy %s %s at r%d: %w", verb, key, rev, err)
	}
	if !utf8.Valid(out.buf.Bytes()) {
		return nil, errors.New("invalid UTF-8 in gallery policy")
	}
	return out.buf.Bytes(), nil
}
func (s Source) list(ctx context.Context, rev int64, dir string) ([]string, error) {
	raw, err := s.read(ctx, rev, "tree", dir)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n"), "\n")
	if lines[0] != dir+"/" {
		return nil, errors.New("unexpected SVN listing root")
	}
	var names []string
	for _, line := range lines[1:] {
		n, ok := strings.CutPrefix(line, dir+"/")
		base := strings.TrimSuffix(n, "/")
		if !ok || base == "" || strings.Contains(base, "/") || base == "." || base == ".." {
			return nil, errors.New("unexpected SVN child")
		}
		names = append(names, n)
	}
	return names, nil
}
func (s Source) cat(ctx context.Context, rev int64, key string, dst any) error {
	b, e := s.read(ctx, rev, "cat", key)
	if e != nil {
		return e
	}
	return decodeRecord(b, dst)
}

// Reject ambiguous records rather than letting the last duplicate key widen
// a prefix or change the owner. Struct decoding otherwise also folds case.
func decodeRecord(raw []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var visit func(int) error
	visit = func(depth int) error {
		if depth > 32 {
			return errors.New("gallery record nested too deeply")
		}
		token, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		seen := map[string]bool{}
		for d.More() {
			if delim == '{' {
				k, err := d.Token()
				if err != nil {
					return err
				}
				key, ok := k.(string)
				fold := strings.ToLower(key)
				if !ok || seen[fold] {
					return errors.New("duplicate gallery record key")
				}
				seen[fold] = true
			}
			if err := visit(depth + 1); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	}
	if err := visit(0); err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

// Build returns a complete view or no bytes. The publisher supplies an epoch
// and an explicit canonical service revision; no read falls back to HEAD.
func (s Source) Build(ctx context.Context, realm string, rev, epoch int64, now time.Time) ([]byte, error) {
	if !filepath.IsAbs(s.Tool) || !filepath.IsAbs(s.Repository) || !path.IsAbs(s.ContentRoot) || path.Clean(s.ContentRoot) != s.ContentRoot || !id(realm) || rev < 1 || epoch < 1 || now.IsZero() {
		return nil, errors.New("invalid gallery projection inputs")
	}
	var rr struct {
		Schema string
		Realm  string `json:"realm_id"`
		State  string
	}
	if err := s.cat(ctx, rev, "admin/realms/"+realm+".json", &rr); err != nil {
		return nil, err
	}
	if rr.Schema != "filees.realm/v1" || rr.Realm != realm || rr.State != "active" {
		return nil, errors.New("active realm not confirmed")
	}
	v := view{"filees.gallery-view/v1", realm, epoch, rev, now.UTC(), []own{}, []struct{}{}}
	// Distinguish an absent optional directory from a failed read.
	dir := "admin"
	for _, child := range []string{"gallery", "declarations"} {
		names, e := s.list(ctx, rev, dir)
		if e != nil {
			return nil, e
		}
		found := false
		for _, n := range names {
			if n == child {
				return nil, errors.New("policy directory is a file")
			}
			if n == child+"/" {
				found = true
			}
		}
		if !found {
			return json.MarshalIndent(v, "", "  ")
		}
		dir += "/" + child
	}
	files, e := s.list(ctx, rev, dir)
	if e != nil {
		return nil, e
	}
	sort.Strings(files)
	for _, name := range files {
		repo, ok := strings.CutSuffix(name, ".json")
		if !ok || !id(repo) {
			return nil, errors.New("invalid declaration filename")
		}
		var r struct {
			Schema         string
			ID             string `json:"repo_id"`
			Owner          string `json:"owner_realm_id"`
			State, Purpose string
		}
		if e := s.cat(ctx, rev, "admin/repositories/"+name, &r); e != nil {
			return nil, e
		}
		if r.Schema != "filees.repository/v1" || r.ID != repo || !id(r.Owner) || r.State == "" {
			return nil, errors.New("invalid canonical repository identity")
		}
		if r.Owner != realm || r.State != "active" || r.Purpose != "" {
			continue
		}
		raw, e := s.read(ctx, rev, "cat", dir+"/"+name)
		if e != nil {
			return nil, e
		}
		entry, e := declared(repo, s.ContentRoot, raw)
		if e != nil {
			return nil, e
		}
		if len(entry.Galerize) > 0 {
			v.Own = append(v.Own, entry)
		}
	}
	return json.MarshalIndent(v, "", "  ")
}
func declared(repo, root string, raw []byte) (own, error) {
	var rows []map[string]json.RawMessage
	e := decodeRecord(raw, &rows)
	if e != nil || rows == nil {
		return own{}, errors.New("invalid declarations list")
	}
	o := own{repo, path.Join(root, repo), []string{}, []string{}}
	seen := map[string]bool{}
	for _, r := range rows {
		var p *string
		var g, h *bool
		if len(r) != 3 || json.Unmarshal(r["prefix"], &p) != nil || json.Unmarshal(r["galerize"], &g) != nil || json.Unmarshal(r["shared"], &h) != nil || p == nil || g == nil || h == nil || !validPrefix(*p) || seen[*p] {
			return own{}, errors.New("invalid or duplicate gallery declaration")
		}
		seen[*p] = true
		if *g {
			o.Galerize = append(o.Galerize, *p)
		}
		if *h {
			o.Shared = append(o.Shared, *p)
		}
	}
	sort.Strings(o.Galerize)
	sort.Strings(o.Shared)
	return o, nil
}
