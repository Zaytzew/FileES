package client

import (
	"context"
	"errors"
	"path"
	"strings"
)

// LocalSubtreeStatus is read-only, explicitly recursive and native-only.
// Status(paths) intentionally uses depth empty and is not a subtree proof.
type LocalSubtreeStatuser interface {
	LocalSubtreeStatus(context.Context, string, string) ([]StatusEntry, error)
}

// LocalSiblingStatuses issues a single offline, recursive native inspection
// of disjoint sibling paths. Never widen a selection to their common parent.
func (c *execClient) LocalSiblingStatuses(ctx context.Context, wc string, dirs []string) ([]StatusEntry, error) {
	if !nativeWCOps(c) || len(dirs) < 2 || len(dirs) > 4 {
		return nil, errors.ErrUnsupported
	}
	rels, err := nativeRelatives(wc, dirs)
	if err != nil || len(rels) != len(dirs) || len(nativeBatches(rels)) != 1 {
		return nil, errors.New("invalid sibling observation")
	}
	for i, rel := range rels {
		if rel != dirs[i] || path.Dir(rel) != path.Dir(rels[0]) {
			return nil, errors.New("invalid sibling selection")
		}
		for _, prior := range rels[:i] {
			if strings.EqualFold(rel, prior) {
				return nil, errors.New("duplicate sibling selection")
			}
		}
	}
	raw, err := c.nativeRun(ctx, wc, append([]string{"status", "--inspect-wc", wc, "--depth", "infinity", "--"}, rels...)...)
	if err != nil {
		return nil, err
	}
	entries, ok := raw["entries"].([]any)
	if !ok || len(entries) > 4097 {
		return nil, errors.New("invalid or oversized sibling observation")
	}
	rows := appendNativeStatus(nil, raw)
	if len(rows) != len(entries) {
		return nil, errors.New("unexpected sibling status row")
	}
	return rows, nil
}

func (c *execClient) LocalSubtreeStatus(ctx context.Context, wc, rel string) ([]StatusEntry, error) {
	if !nativeWCOps(c) {
		return nil, errors.ErrUnsupported
	}
	selection := rel
	if rel != "." {
		rels, err := nativeRelatives(wc, []string{rel})
		if err != nil || len(rels) != 1 {
			return nil, errors.New("invalid local subtree selection")
		}
		selection = rels[0]
	}
	args := []string{"status", "--inspect-wc", wc, "--depth", "infinity"}
	if selection != "." {
		args = append(args, "--", selection)
	}
	raw, err := c.nativeRun(ctx, wc, args...)
	if err != nil {
		return nil, err
	}
	rows := appendNativeStatus(nil, raw)
	if len(rows) > 4097 {
		return nil, errors.New("local subtree observation exceeds bounded object budget")
	}
	return rows, nil
}
