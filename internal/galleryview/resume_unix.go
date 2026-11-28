//go:build openbsd || linux

package galleryview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// One private receipt per realm, not an append-only journal. A fresh UUID
// makes a receipt from a previous ticket useless even at the same revision.
type completion struct {
	Schema string `json:"schema"`
	Realm  string `json:"realm_id"`
	ID     string `json:"change_id"`
}

const completionSchema = "filees.gallery-mutation-completed/v1"

func (p Publisher) recordCompletion(ctx context.Context, realm, nonce string) error {
	return p.locked(ctx, realm, func(f realmFiles) error {
		cs, err := f.changes(realm)
		if err != nil {
			return err
		}
		if len(cs) != 1 || cs[0].State != "pending" || cs[0].ID != nonce {
			return ErrUncertainMutation
		}
		raw, err := json.Marshal(completion{completionSchema, realm, nonce})
		if err != nil {
			return err
		}
		return replace(filepath.Join(f.private, "completed.json"), raw, 0600)
	})
}

// Called only with the canonical WC lock held. Re-read the fence (the
// optimistic startup observation might now refer to a different ticket).
func (p Publisher) confirmCompletion(ctx context.Context, realm string) error {
	return p.locked(ctx, realm, func(f realmFiles) error {
		cs, err := f.changes(realm)
		if err != nil {
			return err
		}
		var pending []Change
		for _, c := range cs {
			if c.State == "pending" {
				pending = append(pending, c)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		raw, err := readOptional(filepath.Join(f.private, "completed.json"))
		if err != nil {
			return err
		}
		var receipt completion
		if raw == nil || len(pending) != 1 {
			return ErrUncertainMutation
		}
		if err = decodeRecord(raw, &receipt); err != nil {
			return err
		}
		if receipt != (completion{completionSchema, realm, pending[0].ID}) {
			return ErrUncertainMutation
		}
		return nil
	})
}

var (
	ErrUncertainMutation  = errors.New("gallery mutation outcome requires confirmation")
	ErrPublicationPending = errors.New("gallery change recorded; view publication pending")
)

// Resume is the recovery entry for a provisioned realm. A healthy realm
// needs no SVN subprocess, lock creation, epoch increment or filesystem write.
// Only the writer layer may provide a proof that every possible commit has
// ended AND no staged change remains. A free WC lock alone is not that proof.
func (p Publisher) Resume(ctx context.Context, realm string, settle func() error) error {
	if err := p.validate(realm); err != nil {
		return err
	}
	dir := filepath.Join(p.ViewRoot, realm)
	if err := trustedDir(dir); err != nil {
		return err
	}
	f := realmFiles{public: dir}
	cs, err := f.changes(realm)
	if err != nil {
		return err
	}
	if len(cs) == 0 {
		// A provisioned realm without declarations still needs an actual
		// empty view. Don't silently leave it at policy_pending forever.
		info, err := os.Lstat(filepath.Join(dir, "view.json"))
		if err == nil {
			if !info.Mode().IsRegular() || info.Size() == 0 {
				return errors.New("invalid published gallery view")
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	var target int64
	for _, c := range cs {
		if c.State == "pending" {
			return p.Recover(ctx, realm, func() error {
				err := p.confirmCompletion(ctx, realm)
				if errors.Is(err, ErrUncertainMutation) && settle != nil {
					return settle()
				}
				return err
			})
		}
		target = max(target, c.Revision)
	}
	// A concurrent publication may have advanced the watermark. HEAD must
	// cover the durable fence; never reinterpret rollback as success.
	head, err := p.head(ctx)
	if err == nil && head < target {
		err = fmt.Errorf("service HEAD r%d below committed fence r%d", head, target)
	}
	if err == nil {
		err = p.Rebuild(ctx, realm, head)
	}
	if err != nil {
		return errors.Join(ErrPublicationPending, err)
	}
	return nil
}
