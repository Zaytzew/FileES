// Package wcmove implements a verified cross-volume WC transfer. Ordinary
// files use the default backend; Cloud Files require an explicit CloudFS.
// Its caller owns quiesce/admission and must persist the new lifecycle path
// before calling Cleanup. No repository commands or registration changes occur here.
package wcmove

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"filees/internal/durable"
)

type entry struct {
	Path     string
	Mode     fs.FileMode
	Size     int64
	Modified int64
	Hash     string
	Cloud    string `json:",omitempty"`
	Resident int64  `json:",omitempty"`
}
type Move struct {
	Schema     string
	Source     string
	Target     string
	Stage      string
	Retained   string
	Phase      string
	Entries    []entry
	RootMode   fs.FileMode
	journal    string
	checkpoint func(string) error
	available  func(string) (int64, error)
	copy       func(context.Context, string, string, fs.FileMode) error
	cloud      CloudFS
}

// Open binds a private, daemon-owned journal to exact disjoint roots. Existing
// manifests are never regenerated from a changed source during recovery.
func Open(journal, source, target string) (*Move, error) {
	return OpenContext(context.Background(), journal, source, target)
}

func OpenContext(ctx context.Context, journal, source, target string) (*Move, error) {
	return openContext(ctx, journal, source, target, nil)
}

func openContext(ctx context.Context, journal, source, target string, cloud CloudFS) (*Move, error) {
	for _, p := range []string{journal, source, target} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == filepath.Dir(p) {
			return nil, errors.New("move requires absolute non-root paths")
		}
	}
	if overlap(source, target) || overlap(source, journal) || overlap(target, journal) {
		return nil, errors.New("move paths overlap")
	}
	sum := sha256.Sum256([]byte(journal + "\x00" + source + "\x00" + target))
	token := hex.EncodeToString(sum[:12])
	m := &Move{Schema: "filees.wc-cross-volume/v1", Source: source, Target: target, Stage: filepath.Join(filepath.Dir(target), ".filees-move-"+token), Retained: filepath.Join(filepath.Dir(source), ".filees-retained-"+token), Phase: "copying", journal: journal}
	m.cloud = cloud
	if cloud != nil {
		m.Schema = "filees.cfapi-cross-volume/v1"
	}
	if err := plainAncestors(journal); err != nil {
		return nil, err
	}
	f, err := os.Open(journal)
	if err == nil {
		defer f.Close()
		var saved Move
		dec := json.NewDecoder(io.LimitReader(f, 64<<20))
		dec.DisallowUnknownFields()
		if err = dec.Decode(&saved); err != nil {
			return nil, err
		}
		if err = dec.Decode(&struct{}{}); err != io.EOF {
			return nil, errors.New("trailing move journal data")
		}
		if saved.Schema != m.Schema || saved.Source != m.Source || saved.Target != m.Target || saved.Stage != m.Stage || saved.Retained != m.Retained {
			return nil, errors.New("move journal identity mismatch")
		}
		switch saved.Phase {
		case "copying", "sealed", "ready", "cleanup", "done":
		default:
			return nil, errors.New("invalid move phase")
		}
		seen := map[string]bool{}
		for _, e := range saved.Entries {
			if !validRelative(e.Path) || seen[e.Path] || e.Mode.Type() != 0 && !e.Mode.IsDir() || (!e.Mode.IsDir() && len(e.Hash) != 64) || (e.Cloud != "" && cloud == nil) || e.Resident < 0 {
				return nil, errors.New("invalid move inventory")
			}
			seen[e.Path] = true
		}
		saved.journal = journal
		saved.cloud = cloud
		if err := saved.validateCloudRoots(ctx); err != nil {
			return nil, err
		}
		return &saved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := m.validateCloudRoots(ctx); err != nil {
		return nil, err
	}
	for _, p := range []string{target, m.Stage, m.Retained} {
		if _, err = os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("move destination/evidence already exists: %s", p)
		}
	}
	if err = m.plainAncestors(source); err != nil {
		return nil, err
	}
	if err = m.plainAncestors(target); err != nil {
		return nil, err
	}
	m.Entries, err = m.inventory(ctx, source)
	if err != nil {
		return nil, err
	}
	rootInfo, err := os.Stat(source)
	if err != nil {
		return nil, err
	}
	m.RootMode = rootInfo.Mode().Perm()
	if err = os.MkdirAll(filepath.Dir(journal), 0700); err != nil {
		return nil, err
	}
	if err = m.save(); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Move) save() error {
	if err := plainAncestors(m.journal); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(b) > 64<<20 {
		return errors.New("cross-volume move inventory exceeds journal limit")
	}
	f, err := os.CreateTemp(filepath.Dir(m.journal), ".move-*.tmp")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(name, m.journal); err != nil {
		return err
	}
	return durable.SyncDirectory(filepath.Dir(m.journal))
}

func overlap(a, b string) bool {
	r, e := filepath.Rel(a, b)
	return e == nil && (r == "." || r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))) || inside(b, a)
}
func inside(a, b string) bool {
	r, e := filepath.Rel(a, b)
	return e == nil && (r == "." || r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)))
}

func validRelative(p string) bool {
	return p != "." && fs.ValidPath(p) && !strings.Contains(p, "\\") && filepath.IsLocal(filepath.FromSlash(p))
}
func plainAncestors(p string) error {
	for {
		st, err := os.Lstat(p)
		if err == nil {
			if err = plain(p, st); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		next := filepath.Dir(p)
		if next == p {
			return nil
		}
		p = next
	}
}
func inventory(ctx context.Context, root string) ([]entry, error) {
	return inventoryWith(ctx, root, &Move{})
}
func inventoryWith(ctx context.Context, root string, m *Move) ([]entry, error) {
	if err := m.plainAncestors(root); err != nil {
		return nil, err
	}
	var result []entry
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if err = m.check(p, st); err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		e := entry{Path: filepath.ToSlash(rel), Mode: st.Mode(), Size: st.Size(), Modified: st.ModTime().UnixNano()}
		if m.cloud != nil {
			if e.Path == ".filees-cloud-move-part" {
				return errors.New("reserved Cloud Files move path exists")
			}
			e.Cloud, e.Resident, err = m.cloud.Describe(ctx, p, st)
			if err != nil {
				return err
			}
			// Cloud reparse objects are represented by their semantic type, not
			// Windows' exposed/disguised Go ModeIrregular or ModeSymlink bits.
			if e.Cloud != "" {
				e.Mode = 0600 // Windows attributes live in the Cloud snapshot.
				if st.IsDir() {
					e.Mode = fs.ModeDir | 0700
				}
			}
		}
		if !validRelative(e.Path) {
			return errors.New("move entry has a non-portable or unsafe path")
		}
		if st.IsDir() {
			e.Size = 0
			e.Modified = 0
		} else if e.Cloud == "" {
			e.Hash, err = m.digest(ctx, p)
			if err != nil {
				return err
			}
		} else {
			h := sha256.Sum256([]byte(e.Cloud))
			e.Hash = hex.EncodeToString(h[:])
		}
		result = append(result, e)
		return nil
	})
	return result, err
}
func digest(ctx context.Context, path string) (string, error) {
	return digestWith(ctx, path, &Move{})
}
func digestWith(ctx context.Context, path string, m *Move) (string, error) {
	if err := m.plainAncestors(path); err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.CopyBuffer(h, contextReader{ctx, f}, make([]byte, 256<<10))
	return hex.EncodeToString(h.Sum(nil)), err
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}
func (m *Move) verify(ctx context.Context, root string) error {
	got, err := m.inventory(ctx, root)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(got, m.Entries) {
		return fmt.Errorf("move inventory changed at %s; preserving both copies", root)
	}
	return nil
}
func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// Prepare resumes the same byte-verified snapshot, exposes only a complete
// destination, and keeps the old tree at Retained until lifecycle activation.
func (m *Move) Prepare(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, p := range []string{m.Source, m.Target, m.Stage, m.Retained} {
		if err := m.plainAncestors(p); err != nil {
			return err
		}
	}
	if m.Phase == "done" || m.Phase == "cleanup" {
		return errors.New("move already activated")
	}
	if m.Phase == "ready" {
		return m.verify(ctx, m.Target)
	}
	if m.Phase == "copying" {
		if exists(m.Target) || exists(m.Retained) {
			return errors.New("unexpected destination or retained source")
		}
		if err := m.verify(ctx, m.Source); err != nil {
			return err
		}
		if err := m.checkSpace(); err != nil {
			return err
		}
		if err := os.MkdirAll(m.Stage, 0700); err != nil {
			return err
		}
		if m.cloud != nil {
			if err := m.cloud.PrepareRoot(ctx, m.Stage); err != nil {
				return err
			}
		}
		for _, e := range m.Entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			src := filepath.Join(m.Source, filepath.FromSlash(e.Path))
			dst := filepath.Join(m.Stage, filepath.FromSlash(e.Path))
			if err := m.plainAncestors(dst); err != nil {
				return err
			}
			if e.Cloud != "" {
				if exists(dst) {
					if err := m.cloud.Finalize(ctx, dst, e.Cloud); err != nil {
						return err
					}
					st, err := os.Lstat(dst)
					if err != nil {
						return err
					}
					got, _, err := m.cloud.Describe(ctx, dst, st)
					if err != nil {
						return err
					}
					if got != e.Cloud {
						return fmt.Errorf("staged placeholder differs: %s", e.Path)
					}
					continue
				}
				part := dst
				if !e.Mode.IsDir() {
					part = filepath.Join(m.Stage, ".filees-cloud-move-part")
					if exists(part) {
						if err := m.cloud.Remove(ctx, part); err != nil {
							return err
						}
					}
				}
				if err := m.cloud.Copy(ctx, src, part, e.Cloud); err != nil {
					return fmt.Errorf("copy placeholder %s: %w", e.Path, err)
				}
				st, err := os.Lstat(part)
				if err != nil {
					return err
				}
				got, _, err := m.cloud.Describe(ctx, part, st)
				if err != nil {
					return err
				}
				if got != e.Cloud {
					return fmt.Errorf("placeholder verification failed: %s", e.Path)
				}
				if part != dst {
					if err := os.Rename(part, dst); err != nil {
						return err
					}
				}
				if err := m.cloud.Finalize(ctx, dst, e.Cloud); err != nil {
					return err
				}
				if err := durable.SyncDirectory(filepath.Dir(dst)); err != nil {
					return err
				}
				if m.checkpoint != nil {
					if err := m.checkpoint("file"); err != nil {
						return err
					}
				}
				continue
			}
			if e.Mode.IsDir() && e.Cloud == "" {
				if err := os.MkdirAll(dst, e.Mode.Perm()|0700); err != nil {
					return err
				}
				continue
			}
			if exists(dst) {
				h, err := m.digest(ctx, dst)
				if err != nil {
					return err
				}
				if h != e.Hash {
					return fmt.Errorf("staged file differs: %s", e.Path)
				}
				continue
			}
			part := m.Stage + ".part"
			if err := plainAncestors(part); err != nil {
				return err
			}
			if exists(part) {
				st, err := os.Lstat(part)
				if err != nil {
					return err
				}
				if !st.Mode().IsRegular() {
					return errors.New("partial-copy path is not a regular file")
				}
				if err := os.Chmod(part, 0600); err != nil {
					return err
				}
				if err := os.Remove(part); err != nil {
					return err
				}
			}
			copy := m.copy
			if copy == nil {
				copy = copyFile
			}
			if err := copy(ctx, src, part, e.Mode); err != nil {
				return fmt.Errorf("copy %s: %w", e.Path, err)
			}
			h, err := m.digest(ctx, part)
			if err != nil {
				return err
			}
			if h != e.Hash {
				return fmt.Errorf("copy verification failed: %s", e.Path)
			}
			when := time.Unix(0, e.Modified)
			if err = os.Chtimes(part, when, when); err != nil {
				return err
			}
			if err = os.Rename(part, dst); err != nil {
				return err
			}
			if err = durable.SyncDirectory(filepath.Dir(dst)); err != nil {
				return err
			}
			if m.checkpoint != nil {
				if err = m.checkpoint("file"); err != nil {
					return err
				}
			}
		}
		// Children first: a restrictive directory must not prevent copying its files.
		for i := len(m.Entries) - 1; i >= 0; i-- {
			e := m.Entries[i]
			if e.Mode.IsDir() && e.Cloud == "" {
				if err := os.Chmod(filepath.Join(m.Stage, filepath.FromSlash(e.Path)), e.Mode.Perm()); err != nil {
					return err
				}
				if err := durable.SyncDirectory(filepath.Join(m.Stage, filepath.FromSlash(e.Path))); err != nil {
					return err
				}
			}
		}
		if err := m.verify(ctx, m.Stage); err != nil {
			return err
		}
		if err := m.verify(ctx, m.Source); err != nil {
			return err
		}
		m.Phase = "sealed"
		if err := os.Chmod(m.Stage, m.RootMode); err != nil {
			return err
		}
		if err := m.save(); err != nil {
			return err
		}
	}
	if m.Phase == "sealed" {
		// A crash between either rename and the journal write is unambiguous.
		if exists(m.Source) == exists(m.Retained) {
			return errors.New("ambiguous source/retained move roots")
		}
		if exists(m.Source) {
			if err := m.verify(ctx, m.Source); err != nil {
				return err
			}
			if err := renameNoReplace(m.Source, m.Retained); err != nil {
				return err
			}
			if err := durable.SyncDirectory(filepath.Dir(m.Source)); err != nil {
				return err
			}
			if m.checkpoint != nil {
				if err := m.checkpoint("retained"); err != nil {
					return err
				}
			}
		}
		if err := m.verify(ctx, m.Retained); err != nil {
			return err
		}
		if exists(m.Stage) == exists(m.Target) {
			return errors.New("ambiguous staged/destination move roots")
		}
		if exists(m.Stage) {
			if err := m.verify(ctx, m.Stage); err != nil {
				return err
			}
			if err := renameNoReplace(m.Stage, m.Target); err != nil {
				return err
			}
			if err := durable.SyncDirectory(filepath.Dir(m.Target)); err != nil {
				return err
			}
			if m.checkpoint != nil {
				if err := m.checkpoint("target"); err != nil {
					return err
				}
			}
		}
		if err := m.verify(ctx, m.Target); err != nil {
			return err
		}
		m.Phase = "ready"
		return m.save()
	}
	return nil
}

func (m *Move) checkSpace() error {
	probe := m.available
	if probe == nil {
		probe = availableSpace
	}
	free, err := probe(filepath.Dir(m.Target))
	if err != nil {
		return fmt.Errorf("inspect destination capacity: %w", err)
	}
	const margin = int64(64 << 20)
	required := margin
	for _, e := range m.Entries {
		if !e.Mode.IsDir() && !exists(filepath.Join(m.Stage, filepath.FromSlash(e.Path))) {
			size := e.Size
			if e.Cloud != "" {
				size = e.Resident
			}
			if size < 0 || size > int64(^uint64(0)>>1)-required {
				return errors.New("move size overflow")
			}
			required += size
		}
	}
	if free < required {
		return fmt.Errorf("not enough space on destination: need %d bytes including reserve, available %d", required, free)
	}
	return nil
}

// Cleanup may ONLY be called after the caller durably adopted Target. Remove
// individual proven entries, never RemoveAll or an unverified additional file.
func (m *Move) Cleanup(ctx context.Context) error {
	if m.Phase == "done" {
		return nil
	}
	if m.Phase != "ready" && m.Phase != "cleanup" {
		return errors.New("move is not ready for activation cleanup")
	}
	if err := m.plainAncestors(m.Retained); err != nil {
		return err
	}
	if m.Phase == "ready" {
		if err := m.verify(ctx, m.Retained); err != nil {
			return err
		}
		m.Phase = "cleanup"
		if err := m.save(); err != nil {
			return err
		}
	}
	allowed := map[string]entry{}
	for _, e := range m.Entries {
		allowed[e.Path] = e
	}
	if exists(m.Retained) {
		// Missing entries are expected after an interrupted cleanup; new/changed ones
		// are not. Validate the remainder before removing any more of it.
		remaining, err := m.inventory(ctx, m.Retained)
		if err != nil {
			return err
		}
		for _, e := range remaining {
			want, ok := allowed[e.Path]
			// An interrupted deletion may have made a directory writable. Byte,
			// type and timestamp identities must still match the original manifest.
			if e.Mode.Type() == want.Mode.Type() {
				e.Mode = want.Mode
			}
			if !ok || !reflect.DeepEqual(want, e) {
				return errors.New("retained source changed; cleanup refused")
			}
		}
		if err = os.Chmod(m.Retained, 0700); err != nil {
			return err
		}
		for _, e := range remaining {
			if e.Mode.IsDir() && e.Cloud == "" {
				if err = os.Chmod(filepath.Join(m.Retained, filepath.FromSlash(e.Path)), 0700); err != nil {
					return err
				}
			}
		}
		for i := len(remaining) - 1; i >= 0; i-- {
			if err = ctx.Err(); err != nil {
				return err
			}
			p := filepath.Join(m.Retained, filepath.FromSlash(remaining[i].Path))
			if remaining[i].Cloud != "" {
				if err = m.cloud.Remove(ctx, p); err != nil {
					return err
				}
				if m.checkpoint != nil {
					if err = m.checkpoint("deleted"); err != nil {
						return err
					}
				}
				continue
			}
			if err = os.Chmod(p, 0700); err != nil {
				return err
			}
			if err = os.Remove(p); err != nil {
				return err
			}
			if m.checkpoint != nil {
				if err = m.checkpoint("deleted"); err != nil {
					return err
				}
			}
		}
		if m.cloud != nil {
			if err = m.cloud.RetireRoot(ctx, m.Retained); err != nil {
				return err
			}
		}
		if err = os.Remove(m.Retained); err != nil {
			return err
		}
		if err = durable.SyncDirectory(filepath.Dir(m.Retained)); err != nil {
			return err
		}
	}
	m.Phase = "done"
	return m.save()
}
