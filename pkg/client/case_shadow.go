package client

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"runtime"
	"strings"

	"filees/pkg/portablepath"
)

// CaseShadowSelection binds the narrow Windows incoming-add conflict to the
// remote move intent and the exact local spelling that must survive.
type CaseShadowSelection struct {
	Move    RemoteTreeMove
	Sibling string
}

func (s CaseShadowSelection) validate() error {
	if err := ValidateRemoteTreeMove(s.Move); err != nil {
		return err
	}
	if s.Move.BaseRevision < 1 || !remoteTreePath(s.Sibling) || s.Sibling == s.Move.Source ||
		!strings.EqualFold(s.Sibling, s.Move.Source) ||
		path.Dir(s.Move.Destination) != path.Dir(s.Move.Source) ||
		path.Dir(s.Sibling) != path.Dir(s.Move.Source) ||
		strings.EqualFold(s.Move.Destination, s.Sibling) ||
		portablepath.SegmentProblem(path.Base(s.Move.Destination)) != nil {
		return errors.New("case conflict: exact sibling spellings and a distinct destination required")
	}
	return nil
}

// PlanCaseShadow proves both spellings and the free destination against one
// explicit HEAD and the matching local WC. It is read-only and does not
// supply publication permission or the person's consent.
func (c *execClient) PlanCaseShadow(ctx context.Context, wc string, s CaseShadowSelection) (int64, error) {
	origin, err := c.inspectCaseShadow(ctx, wc, s)
	if err != nil {
		return 0, err
	}
	m := s.Move
	raw, err := c.nativeRemote(ctx, "", "info", "--url", m.RootURL)
	if err != nil {
		return 0, err
	}
	info, err := parseNativeInfo(raw)
	if err != nil {
		return 0, err
	}
	if info.URL != m.RootURL || info.ReposRootURL != m.RootURL ||
		info.ReposUUID != m.UUID || info.Revision != m.BaseRevision {
		return 0, errors.New("case conflict: server HEAD or repository binding changed")
	}
	parentURL := m.RootURL
	if dir := path.Dir(m.Source); dir != "." {
		u, err := url.Parse(m.RootURL)
		if err != nil {
			return 0, err
		}
		u.Path, u.RawPath = strings.TrimSuffix(u.Path, "/")+"/"+dir, ""
		parentURL = u.String()
	}
	entries, err := c.HistoryList(ctx, parentURL, m.BaseRevision)
	if err != nil {
		return 0, err
	}
	source, sibling, destination := path.Base(m.Source), path.Base(s.Sibling), path.Base(m.Destination)
	var sourceFile, siblingFile bool
	for _, e := range entries {
		switch {
		case e.Name == source:
			sourceFile = e.Kind == "file"
		case e.Name == sibling:
			siblingFile = e.Kind == "file"
		case strings.EqualFold(e.Name, source) || strings.EqualFold(e.Name, destination):
			return 0, errors.New("case conflict: server listing contains another collation or the destination")
		}
	}
	if !sourceFile || !siblingFile {
		return 0, errors.New("case conflict: both exact file names are not present at the planned HEAD")
	}
	return origin, nil
}

func (c *execClient) inspectCaseShadow(ctx context.Context, wc string, s CaseShadowSelection) (int64, error) {
	origin, err := c.caseShadow(ctx, wc, s, 0, s.Move.BaseRevision)
	if err == nil && (origin < 1 || origin > s.Move.BaseRevision) {
		return 0, errors.New("case conflict: invalid origin receipt")
	}
	return origin, err
}

func (c *execClient) caseShadow(ctx context.Context, wc string, s CaseShadowSelection, origin, revision int64) (int64, error) {
	if err := s.validate(); err != nil {
		return 0, err
	}
	if runtime.GOOS != "windows" || !nativeWCOps(c) {
		return 0, errors.ErrUnsupported
	}
	if err := c.nativeRequireFeature(ctx, "reconcile_case_shadow_v1"); err != nil {
		return 0, err
	}
	m := s.Move
	raw, err := c.nativeRun(ctx, wc, "reconcile-case-shadow", "--wc", wc, "--url", m.RootURL,
		"--uuid", m.UUID, "--origin", fmt.Sprint(origin), "--revision", fmt.Sprint(revision),
		"--", m.Source, s.Sibling, m.Destination)
	if err != nil {
		return 0, err
	}
	got, err := nativeRevisionValue(raw, "origin", false)
	want := "inspected"
	if origin != 0 {
		want = "reconciled"
	}
	if err != nil || raw["state"] != want || (origin != 0 && got != origin) {
		return 0, errors.New("case conflict: invalid local reconciliation receipt")
	}
	return got, nil
}

// FinishCaseShadow independently locates the remote move receipt and completes
// the corresponding local work. It never sends a remote mutation. The
// coordinator must own the WC writer for this entire call and retain the
// immutable move intent and original conflict revision on any error.
func (c *execClient) FinishCaseShadow(ctx context.Context, wc string, s CaseShadowSelection, origin int64) error {
	if err := s.validate(); err != nil {
		return err
	}
	if origin < 1 || origin > s.Move.BaseRevision || runtime.GOOS != "windows" || !nativeWCOps(c) {
		return errors.ErrUnsupported
	}
	if err := c.nativeRequireFeature(ctx, "reconcile_case_shadow_v1"); err != nil {
		return err
	}
	m := s.Move
	receipt, err := c.InspectRemoteTreeMove(ctx, m)
	if err != nil {
		return err
	}
	if receipt == nil {
		return errors.New("case conflict: remote rename is not yet confirmed")
	}
	if receipt.Revision != m.BaseRevision+1 {
		return errors.New("case conflict: another server revision intervened; refusing a wider update")
	}
	local, err := c.nativeInfo(ctx, wc, "")
	if err != nil {
		return err
	}
	if local.URL != m.RootURL || local.ReposUUID != m.UUID {
		return errors.New("case conflict: working copy repository binding changed")
	}
	switch local.Revision {
	case m.BaseRevision:
		got, err := c.inspectCaseShadow(ctx, wc, s)
		if err != nil {
			return err
		}
		if got != origin {
			return errors.New("case conflict: original revision changed")
		}
		if err := c.nativeRequireUpdateChanges(ctx); err != nil {
			return err
		}
		raw, err := c.nativeRemote(ctx, wc, "update", "--wc", wc, "--revision", fmt.Sprint(receipt.Revision))
		if err != nil {
			return err
		}
		if _, err := nativeUpdateReceipt(raw); err != nil {
			return err
		}
		got, err = nativeRevisionValue(raw, "revision", false)
		if err != nil || got != receipt.Revision {
			return errors.New("case conflict: local update did not confirm the rename revision")
		}
	case receipt.Revision:
		// A prior attempt may have applied the update and lost its reply.
	default:
		return errors.New("case conflict: working copy revision changed; not downgrading")
	}
	_, err = c.caseShadow(ctx, wc, s, origin, receipt.Revision)
	return err
}
