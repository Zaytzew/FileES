//go:build openbsd || linux

package galleryview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"filees/internal/fsdurable"
	"filees/pkg/repoworker"
	"github.com/google/uuid"
)

// Publisher requires pre-provisioned, disjoint local roots. Only the service
// writer may modify either; reader group/ACL inheritance is an installer duty.
// ActivationRoot is the existing service WC lock domain, never reader-visible.
type Publisher struct {
	Source                              Source
	ViewRoot, StateRoot, ActivationRoot string
}
type realmFiles struct{ public, private string }
type watermark struct {
	Realm    string `json:"realm_id"`
	Epoch    int64  `json:"epoch"`
	Revision int64  `json:"source_rev"`
}

var canonicalDirectory = filepath.EvalSymlinks

func trustedDir(path string) error {
	if path == "/" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("gallery root must be canonical and absolute")
	}
	real, e := canonicalDirectory(path)
	if e != nil {
		return e
	}
	if real != path {
		return errors.New("aliased gallery directory")
	}
	info, e := os.Stat(path)
	if e != nil {
		return e
	}
	if !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("unsafe gallery directory %s", path)
	}
	return nil
}
func (p Publisher) validate(realm string) error {
	if !id(realm) {
		return errors.New("invalid gallery realm")
	}
	for _, root := range []string{p.ViewRoot, p.StateRoot, p.ActivationRoot} {
		if e := trustedDir(root); e != nil {
			return e
		}
	}
	// StateRoot may be a private child of ActivationRoot, but neither private
	// state nor activation metadata can be nested under a reader-visible root.
	for _, r := range []string{p.ActivationRoot, p.StateRoot} {
		if r == p.ViewRoot || strings.HasPrefix(r+"/", p.ViewRoot+"/") || strings.HasPrefix(p.ViewRoot+"/", r+"/") {
			return errors.New("overlapping gallery roots")
		}
	}
	return nil
}
func childDir(root, realm string, mode os.FileMode) (string, error) {
	d := filepath.Join(root, realm)
	if e := os.Mkdir(d, mode); e != nil && !errors.Is(e, os.ErrExist) {
		return "", e
	}
	if e := trustedDir(d); e != nil {
		return "", e
	}
	// Also sync on retry: a previous creator might have failed after mkdir.
	return d, fsdurable.SyncDir(root)
}
func (p Publisher) locked(ctx context.Context, realm string, fn func(realmFiles) error) error {
	if e := p.validate(realm); e != nil {
		return e
	}
	private, e := childDir(p.StateRoot, realm, 0700)
	if e != nil {
		return e
	}
	return repoworker.WithFileLockContext(ctx, filepath.Join(private, "publish.lock"), func() error {
		public, e := childDir(p.ViewRoot, realm, 0750)
		if e != nil {
			return e
		}
		return fn(realmFiles{public, private})
	})
}
func replace(path string, b []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, e := os.CreateTemp(dir, ".gallery-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	// Leave temporary files private until all bytes have been written.
	if _, e = f.Write(b); e == nil {
		e = f.Chmod(mode)
	}
	if e == nil {
		e = f.Sync()
	}
	e = errors.Join(e, f.Close())
	if e != nil {
		return e
	}
	if e = os.Rename(f.Name(), path); e != nil {
		return e
	}
	return fsdurable.SyncDir(dir)
}
func readOptional(path string) ([]byte, error) {
	i, e := os.Lstat(path)
	if errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if !i.Mode().IsRegular() {
		return nil, errors.New("unexpected gallery metadata file type")
	}
	b, e := os.ReadFile(path)
	if e == nil && len(b) == 0 {
		return nil, errors.New("empty gallery metadata file")
	}
	return b, e
}
func (f realmFiles) changes(realm string) ([]Change, error) {
	b, e := readOptional(filepath.Join(f.public, "policy.fence"))
	if e != nil || b == nil {
		return nil, e
	}
	var v struct {
		Schema  string
		Realm   string `json:"realm_id"`
		Changes []Change
	}
	if e = decodeRecord(b, &v); e != nil {
		return nil, e
	}
	if v.Schema != "filees.gallery-fence/v1" || v.Realm != realm || len(v.Changes) == 0 {
		return nil, errors.New("invalid on-disk gallery fence")
	}
	_, _, e = Fence(realm, 1, v.Changes)
	return v.Changes, e
}
func (f realmFiles) saveFence(realm string, cs []Change) error {
	path := filepath.Join(f.public, "policy.fence")
	b, _, e := Fence(realm, 1, cs)
	if e != nil {
		return e
	}
	if b != nil {
		return replace(path, b, 0640)
	}
	if e = os.Remove(path); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	return fsdurable.SyncDir(f.public)
}
func (f realmFiles) high(realm string) (watermark, error) {
	var h watermark
	b, e := readOptional(filepath.Join(f.private, "watermark.json"))
	if e != nil {
		return h, e
	}
	if b != nil {
		if e = decodeRecord(b, &h); e != nil {
			return h, e
		}
		if h.Realm != realm || h.Epoch < 1 || h.Revision < 1 {
			return h, errors.New("invalid gallery watermark")
		}
	}
	v, e := readOptional(filepath.Join(f.public, "view.json"))
	if e != nil {
		return h, e
	}
	if v != nil {
		var old view
		if e = decodeRecord(v, &old); e != nil {
			return h, e
		}
		if old.Schema != "filees.gallery-view/v1" || old.Realm != realm || old.Epoch < 1 || old.Revision < 1 || old.Epoch > h.Epoch || old.Revision > h.Revision {
			return h, errors.New("inconsistent existing gallery view")
		}
	}
	return h, nil
}

// Rebuild reads canonical policy outside the publication lock. A late build
// cannot overwrite a newer revision, even when view.json has disappeared.
func (p Publisher) Rebuild(ctx context.Context, realm string, revision int64) error {
	if e := p.validate(realm); e != nil {
		return e
	}
	raw, e := p.Source.Build(ctx, realm, revision, 1, time.Now())
	if e != nil {
		return e
	}
	var v view
	if e = json.Unmarshal(raw, &v); e != nil {
		return e
	}
	return p.locked(ctx, realm, func(f realmFiles) error {
		cs, e := f.changes(realm)
		if e != nil {
			return e
		}
		h, e := f.high(realm)
		if e != nil {
			return e
		}
		if revision < h.Revision {
			return fmt.Errorf("stale gallery rebuild r%d below r%d", revision, h.Revision)
		}
		if h.Epoch == math.MaxInt64 {
			return errors.New("gallery epoch exhausted")
		}
		v.Epoch = h.Epoch + 1
		b, e := json.Marshal(watermark{realm, v.Epoch, revision})
		if e != nil {
			return e
		}
		if e = replace(filepath.Join(f.private, "watermark.json"), b, 0600); e != nil {
			return e
		}
		b, e = json.MarshalIndent(v, "", "  ")
		if e != nil {
			return e
		}
		if e = replace(filepath.Join(f.public, "view.json"), b, 0640); e != nil {
			return e
		}
		keep := cs[:0]
		for _, c := range cs {
			if c.State == "pending" || c.Revision > revision {
				keep = append(keep, c)
			}
		}
		if len(keep) == len(cs) {
			return nil
		}
		return f.saveFence(realm, keep)
	})
}
func (p Publisher) head(ctx context.Context) (int64, error) {
	if !filepath.IsAbs(p.Source.Tool) || !filepath.IsAbs(p.Source.Repository) {
		return 0, errors.New("invalid gallery SVN source")
	}
	cmd := exec.CommandContext(ctx, p.Source.Tool, "youngest", "--", p.Source.Repository)
	cmd.Env = []string{"LC_CTYPE=C.UTF-8"}
	var out capped
	cmd.Stdout = &out
	if e := cmd.Run(); e != nil {
		return 0, e
	}
	r, e := strconv.ParseInt(strings.TrimSpace(out.buf.String()), 10, 64)
	if e != nil || r < 1 {
		return 0, errors.New("cannot confirm service repository revision")
	}
	return r, nil
}

// Change owns the service WC lock. Its callback must wait for the actual SVN
// commit and its children; success also means no staged change can be
// published later. An uncertain outcome leaves pending; never replay it.
func (p Publisher) Change(ctx context.Context, realm string, commit func() error) error {
	return p.Apply(ctx, realm, nil, commit)
}

// Apply validates a ticket under the service WC lock before installing a
// fence. preflight must have no effects. After a successful commit only
// the projection is retryable, never the canonical mutation.
func (p Publisher) Apply(ctx context.Context, realm string, preflight, commit func() error) error {
	if commit == nil {
		return errors.New("missing canonical mutation")
	}
	return p.apply(ctx, realm, preflight, nil, commit)
}

// prepare runs under both locks, before pending becomes visible. A crash
// between these writes cannot start a canonical transaction.
func (p Publisher) apply(ctx context.Context, realm string, preflight func() error, prepare func(realmFiles, string) error, commit func() error) error {
	if e := p.validate(realm); e != nil {
		return e
	}
	var revision int64
	var completed bool
	err := repoworker.WithFileLockContext(ctx, filepath.Join(p.ActivationRoot, ".service-wc.lock"), func() error {
		if preflight != nil {
			if err := preflight(); err != nil {
				return err
			}
		}
		uid, e := uuid.NewRandom()
		if e != nil {
			return e
		}
		if e = p.locked(ctx, realm, func(f realmFiles) error {
			if _, err := f.high(realm); err != nil {
				return err
			}
			cs, e := f.changes(realm)
			if e != nil {
				return e
			}
			for _, c := range cs {
				if c.State == "pending" {
					return ErrUncertainMutation
				}
			}
			if len(cs) != 0 {
				return ErrPublicationPending
			}
			if prepare != nil {
				if err := prepare(f, uid.String()); err != nil {
					return err
				}
			}
			return f.saveFence(realm, append(cs, Change{ID: uid.String(), State: "pending"}))
		}); e != nil {
			return e
		}
		if e = commit(); e != nil {
			return errors.Join(ErrUncertainMutation, e)
		}
		// Record completion *before* querying youngest. If the query fails
		// or this worker dies, its successor can settle this exact nonce.
		if e = p.recordCompletion(ctx, realm, uid.String()); e != nil {
			return errors.Join(ErrUncertainMutation, e)
		}
		completed = true
		r, e := p.head(ctx)
		if e != nil {
			return errors.Join(ErrUncertainMutation, e)
		}
		if e = p.bind(ctx, realm, uid.String(), r); e != nil {
			return errors.Join(ErrUncertainMutation, e)
		}
		revision = r
		return nil
	})
	if err == nil {
		if err = p.Rebuild(ctx, realm, revision); err == nil {
			return nil
		}
		err = fmt.Errorf("%w (r%d): %w", ErrPublicationPending, revision, err)
	}
	// One immediate publication-only retry after this invocation's verified
	// commit. A startup worker can take over if a fault persists.
	if completed && ctx.Err() == nil {
		if revision > 0 {
			// A failed directory sync may have made the fence disappear
			// in memory. A missing fence is not a durability ACK: publish
			// and sync a covering revision again before reporting success.
			head, retry := p.head(ctx)
			if retry == nil && head < revision {
				return errors.Join(err, errors.New("service HEAD below committed change"))
			}
			if retry == nil {
				retry = p.Rebuild(ctx, realm, head)
			}
			if retry != nil {
				return errors.Join(err, retry)
			}
			return nil
		}
		if retry := p.Resume(ctx, realm, nil); retry != nil {
			return errors.Join(err, retry)
		}
		return nil
	}
	return err
}
func (p Publisher) bind(ctx context.Context, realm, only string, rev int64) error {
	return p.locked(ctx, realm, func(f realmFiles) error {
		cs, e := f.changes(realm)
		if e != nil {
			return e
		}
		changed := false
		h, e := f.high(realm)
		if e != nil {
			return e
		}
		if rev < h.Revision {
			return errors.New("service HEAD below reserved gallery revision")
		}
		for i, c := range cs {
			if c.State == "pending" && (only == "" || only == c.ID) {
				cs[i] = Change{c.ID, "committed", rev}
				changed = true
			}
		}
		if !changed {
			if only != "" {
				return errors.New("lost gallery fence")
			}
			return nil
		}
		return f.saveFence(realm, cs)
	})
}

// Recover never repeats the mutation. settle must establish that no orphan
// commit can still land, under the service lock; absent proof means refusal.
func (p Publisher) Recover(ctx context.Context, realm string, settle func() error) error {
	if settle == nil {
		return errors.New("missing service quiescence check")
	}
	if e := p.validate(realm); e != nil {
		return e
	}
	var r int64
	e := repoworker.WithFileLockContext(ctx, filepath.Join(p.ActivationRoot, ".service-wc.lock"), func() error {
		if e := settle(); e != nil {
			return e
		}
		var e error
		r, e = p.head(ctx)
		if e != nil {
			return e
		}
		return p.bind(ctx, realm, "", r)
	})
	if e != nil {
		return e
	}
	return p.Rebuild(ctx, realm, r)
}
