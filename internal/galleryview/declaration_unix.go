//go:build linux || openbsd

package galleryview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"filees/internal/svnurl"
	control "filees/pkg/control/v1"
)

const intentFile = "declaration-intent.json"

type declarationIntent struct {
	Realm     string                     `json:"realm_id"`
	Client    string                     `json:"client_id"`
	Operation string                     `json:"operation_id"`
	Nonce     string                     `json:"change_id"`
	Payload   control.GalleryDeclaration `json:"declaration"`
}
type declarationReceipt struct {
	Schema  string            `json:"schema"`
	Intent  declarationIntent `json:"intent"`
	Applied bool              `json:"applied"`
}

const receiptSchema = "filees.gallery-declaration-receipt/v1"

var ErrDeclarationDenied = errors.New("gallery declaration refused")
var ErrDeclarationAborted = errors.New("gallery declaration was interrupted before commit")
var errReplay = errors.New("gallery declaration already applied")

func (i declarationIntent) valid() bool {
	b, e := json.Marshal(i.Payload)
	if e != nil {
		return false
	}
	_, e = control.ParseGalleryDeclaration(b)
	return e == nil && id(i.Realm) && id(i.Client) && id(i.Operation) && id(i.Nonce)
}
func (i declarationIntent) slot() string {
	return "admin/gallery/receipts/" + i.Realm + "/" + i.Operation[:2] + "/" + i.Operation
}

// Only an authoritative listing proves absence. Missing parents are collected
// as actions in the same transaction, never created by the preflight.
func (s Source) dirs(ctx context.Context, r int64, dir string) ([]string, error) {
	parent := "admin"
	var missing []string
	for _, name := range strings.Split(strings.TrimPrefix(dir, "admin/"), "/") {
		if len(missing) == 0 {
			list, e := s.list(ctx, r, parent)
			if e != nil {
				return nil, e
			}
			if slices.Contains(list, name) {
				return nil, errors.New("gallery directory has wrong kind")
			}
			if slices.Contains(list, name+"/") {
				parent += "/" + name
				continue
			}
		}
		parent += "/" + name
		missing = append(missing, parent)
	}
	return missing, nil
}
func (p Publisher) receipt(ctx context.Context, r int64, i declarationIntent) (*declarationReceipt, []string, error) {
	m, e := p.Source.dirs(ctx, r, i.slot())
	if e != nil || len(m) > 0 {
		return nil, m, e
	}
	var x declarationReceipt
	// Re-encode and check exact field presence (false is a real outcome).
	raw, e := p.Source.read(ctx, r, "cat", i.slot()+"/result.json")
	if e != nil {
		return nil, nil, e
	}
	if e = decodeRecord(raw, &x); e != nil {
		return nil, nil, e
	}
	canonical, ce := json.Marshal(x)
	if e != nil || ce != nil || !bytes.Equal(raw, canonical) || x.Schema != receiptSchema || !x.Intent.valid() {
		return nil, nil, ErrUncertainMutation
	}
	return &x, nil, nil
}

func (p Publisher) owner(ctx context.Context, r int64, i declarationIntent) error {
	var realm struct {
		Schema, State string
		ID            string `json:"realm_id"`
	}
	var client struct {
		Schema, State, Kind string
		ID                  string `json:"client_id"`
		Realm               string `json:"realm_id"`
	}
	var repo struct {
		Schema, State, Purpose string
		ID                     string `json:"repo_id"`
		Owner                  string `json:"owner_realm_id"`
	}
	for path, out := range map[string]any{"admin/realms/" + i.Realm + ".json": &realm, "admin/clients/" + i.Client + ".json": &client, "admin/repositories/" + i.Payload.RepoID + ".json": &repo} {
		if e := p.Source.cat(ctx, r, path, out); e != nil {
			return e
		}
	}
	if realm.Schema != "filees.realm/v1" || realm.State != "active" || realm.ID != i.Realm || client.Schema != "filees.client-instance/v1" || client.State != "active" || client.Realm != i.Realm || client.ID != i.Client || (client.Kind != "" && client.Kind != "desktop") || repo.Schema != "filees.repository/v1" || repo.ID != i.Payload.RepoID || repo.State != "active" || repo.Owner != i.Realm || repo.Purpose != "" {
		return ErrDeclarationDenied
	}
	dir := "admin/grants/" + i.Payload.RepoID
	m, e := p.Source.dirs(ctx, r, dir)
	if e != nil {
		return e
	}
	if len(m) == 0 {
		g, e := p.Source.list(ctx, r, dir)
		if e != nil {
			return e
		}
		if len(g) > 0 {
			return ErrDeclarationDenied
		}
	}
	return nil
}

type policyRow struct {
	Prefix   string `json:"prefix"`
	Galerize bool   `json:"galerize"`
	Shared   bool   `json:"shared"`
}

func (p Publisher) updatedRows(ctx context.Context, r int64, d control.GalleryDeclaration) ([]byte, []string, error) {
	const dir = "admin/gallery/declarations"
	m, e := p.Source.dirs(ctx, r, dir)
	if e != nil {
		return nil, nil, e
	}
	rows := []policyRow{}
	name := d.RepoID + ".json"
	if len(m) == 0 {
		list, e := p.Source.list(ctx, r, dir)
		if e != nil {
			return nil, nil, e
		}
		if slices.Contains(list, name+"/") {
			return nil, nil, ErrDeclarationDenied
		}
		if slices.Contains(list, name) {
			raw, e := p.Source.read(ctx, r, "cat", dir+"/"+name)
			if e != nil {
				return nil, nil, e
			}
			if _, e = declared(d.RepoID, p.Source.ContentRoot, raw); e != nil {
				return nil, nil, e
			}
			if e = json.Unmarshal(raw, &rows); e != nil {
				return nil, nil, e
			}
		}
	}
	row := policyRow{d.Prefix, d.Galerize, d.Shared}
	pos := slices.IndexFunc(rows, func(x policyRow) bool { return x.Prefix == d.Prefix })
	if pos < 0 {
		rows = append(rows, row)
	} else {
		rows[pos] = row
	}
	b, e := json.Marshal(rows)
	if len(b) > 4<<20 {
		return nil, nil, errors.New("gallery declarations too large")
	}
	return b, m, e
}

// Both settlement and application MUST mkdir the same never-reused slot.
// Even an orphaned svnmucc cannot land after the other transaction wins.
func (p Publisher) writeDecision(ctx context.Context, tool string, r int64, i declarationIntent, missing, declDirs []string, rows []byte) error {
	if !i.valid() || len(missing) == 0 || missing[len(missing)-1] != i.slot() || !filepath.IsAbs(tool) || !filepath.IsAbs(p.Source.Repository) {
		return ErrDeclarationDenied
	}
	u := svnurl.File(p.Source.Repository) + "/"
	args := []string{"--non-interactive", "--no-auth-cache", "-r", strconv.FormatInt(r, 10), "-m", "filees: settle gallery declaration " + i.Operation, "--"}
	seen := map[string]bool{}
	for _, d := range append(slices.Clone(missing), declDirs...) {
		if !seen[d] {
			args = append(args, "mkdir", u+d)
			seen[d] = true
		}
	}
	if rows != nil {
		staged := filepath.Join(p.StateRoot, i.Realm, "declaration-rows.json")
		if e := replace(staged, rows, 0600); e != nil {
			return e
		}
		args = append(args, "put", staged, u+"admin/gallery/declarations/"+i.Payload.RepoID+".json")
	}
	raw, e := json.Marshal(declarationReceipt{receiptSchema, i, rows != nil})
	if e != nil {
		return e
	}
	args = append(args, "put", "-", u+i.slot()+"/result.json")
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Stdin = bytes.NewReader(raw)
	cmd.Env = []string{"LC_CTYPE=C.UTF-8"}
	if e := cmd.Run(); e != nil {
		return fmt.Errorf("gallery SVN decision: %w", e)
	}
	return nil
}

func (p Publisher) SetDeclaration(ctx context.Context, tool, realm, client, op string, d control.GalleryDeclaration, admit func() error) error {
	i := declarationIntent{realm, client, op, op, d}
	if !i.valid() || !filepath.IsAbs(tool) || admit == nil {
		return ErrDeclarationDenied
	}
	var rev int64
	var dirs, declDirs []string
	var rows []byte
	err := p.apply(ctx, realm, func() error {
		if e := admit(); e != nil {
			return e
		}
		var e error
		rev, e = p.head(ctx)
		if e != nil {
			return e
		}
		if e = p.owner(ctx, rev, i); e != nil {
			return e
		}
		var receipt *declarationReceipt
		receipt, dirs, e = p.receipt(ctx, rev, i)
		if e != nil {
			return e
		}
		if receipt != nil {
			expected := i
			expected.Nonce = receipt.Intent.Nonce
			if receipt.Intent != expected {
				return ErrDeclarationDenied
			}
			if !receipt.Applied {
				return ErrDeclarationAborted
			}
			return errReplay
		}
		rows, declDirs, e = p.updatedRows(ctx, rev, d)
		return e
	}, func(f realmFiles, nonce string) error {
		i.Nonce = nonce
		raw, e := json.Marshal(i)
		if e != nil {
			return e
		}
		return replace(filepath.Join(f.private, intentFile), raw, 0600)
	}, func() error { return p.writeDecision(ctx, tool, rev, i, dirs, declDirs, rows) })
	if errors.Is(err, errReplay) {
		return p.ResumeDeclarations(ctx, realm, tool)
	}
	return err
}

// Never replay the requested mutation. If no decision exists, win or lose an
// atomic metadata-only cancellation against the original transaction, then
// require positive canonical evidence for this exact intent.
func (p Publisher) ResumeDeclarations(ctx context.Context, realm, tool string) error {
	return p.Resume(ctx, realm, func() error {
		return p.locked(ctx, realm, func(f realmFiles) error {
			cs, e := f.changes(realm)
			if e != nil {
				return e
			}
			if len(cs) != 1 || cs[0].State != "pending" {
				return ErrUncertainMutation
			}
			raw, e := readOptional(filepath.Join(f.private, intentFile))
			if e != nil {
				return e
			}
			var i declarationIntent
			if raw == nil || decodeRecord(raw, &i) != nil || !i.valid() || i.Nonce != cs[0].ID || i.Realm != realm {
				return ErrUncertainMutation
			}
			rev, e := p.head(ctx)
			if e != nil {
				return e
			}
			x, missing, e := p.receipt(ctx, rev, i)
			if e != nil {
				return e
			}
			if x == nil {
				decisionErr := p.writeDecision(ctx, tool, rev, i, missing, nil, nil)
				rev, e = p.head(ctx)
				if e != nil {
					return e
				}
				x, _, e = p.receipt(ctx, rev, i)
				if e != nil {
					return e
				}
				if x == nil {
					return errors.Join(ErrUncertainMutation, decisionErr)
				}
			}
			if x.Intent != i {
				return ErrUncertainMutation
			}
			return nil
		})
	})
}
