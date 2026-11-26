package commit

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"time"

	"filees/pkg/client"
	"filees/pkg/filepolicy"
	"filees/pkg/portablepath"
	"filees/pkg/watcher"
)

// UnportableName is one object FileES declines to take under control because
// its name cannot exist, unchanged, on every platform this repository is used
// from.
type UnportableName struct {
	Rel string
	// Kind is portablepath.Kind.Token(), and Detail is whatever that kind
	// names - the colliding sibling, or the offending character. The sentence
	// is composed where it is shown: the contract carries no translated text,
	// the same rule PassportIssue follows.
	Kind   string
	Detail string
}

// gateProblem reports why rel cannot be taken under control, or nil when it
// can. It answers about the name alone plus its siblings on disk; whether the
// object is already versioned is the caller's question.
//
// Windows is deliberately expected to see almost nothing here. It cannot be the
// source of these names - the OS refuses CON.txt, a:b.txt and a second file
// differing only in case before any watcher sees them - so the gate does its
// work on the case-sensitive clients, which is exactly where the names come
// from. See implementation notes (not distributed) §2.
func gateProblem(wc, rel string) *portablepath.Problem {
	base := path.Base(rel)
	if problem := portablepath.SegmentProblem(base); problem != nil {
		return problem
	}
	dir := path.Dir(rel)
	if dir == "." {
		dir = ""
	}
	entries, err := os.ReadDir(filepath.Join(wc, filepath.FromSlash(dir)))
	if err != nil {
		// Not being able to look is not evidence of a problem. Refusing here
		// would turn an unreadable directory into a permanent block on every
		// file inside it.
		return nil
	}
	siblings := make([]string, 0, len(entries))
	for _, entry := range entries {
		siblings = append(siblings, entry.Name())
	}
	if other := portablepath.Collides(base, siblings); other != "" {
		return &portablepath.Problem{Kind: portablepath.CaseCollision, Detail: other}
	}
	return nil
}

// refuseUnportable reports whether this event must not be staged, logging the
// reason once per event.
//
// Only new objects are gated. A path already under version control is past this
// question - refusing its modifications would strand work that FileES itself
// accepted earlier, and the name is by then somebody else's to change.
func (s *Service) refuseUnportable(ev watcher.Event) bool {
	if ev.Op != watcher.Added && ev.Op != watcher.Renamed {
		return false
	}
	if s.wc == "" {
		return false
	}
	problem := gateProblem(s.wc, ev.Rel)
	if problem == nil {
		return false
	}
	s.Logger.Warnf("nie obejmuję kontrolą %s: %s", ev.Rel, problem)
	s.wakeUnportableSweep()
	return true
}

// UnportableNames lists everything in the working copy that FileES is declining
// to take under control, derived from what is on disk right now.
//
// It is derived rather than remembered on purpose. A remembered set would have
// to survive restarts and be cleared by whoever fixes the name, and a set that
// drifts from the disk is how a projection ends up telling the owner something
// that stopped being true - which this product has already paid for three
// times. Each sweep uses one status and at most one directory listing per parent.
func (s *Service) UnportableNames(ctx context.Context, wc string) ([]UnportableName, error) {
	status, err := s.Cli.Status(ctx, wc, nil)
	if err != nil {
		return nil, err
	}
	return sweepNameProblems(ctx, wc, status, os.ReadDir)
}

// Group only projection reads. The live add/rename gate always rereads siblings.
func sweepNameProblems(ctx context.Context, wc string, status []client.StatusEntry, readDir func(string) ([]os.DirEntry, error)) ([]UnportableName, error) {
	var candidates []UnportableName
	parents := make(map[string][]int)
	for _, entry := range status {
		if entry.Item != "unversioned" {
			continue
		}
		rel := filepath.ToSlash(entry.Path)
		if filepolicy.IsBuiltinIgnored(rel) {
			continue
		}
		i := len(candidates)
		candidates = append(candidates, UnportableName{Rel: rel})
		if p := portablepath.SegmentProblem(path.Base(rel)); p != nil {
			candidates[i].Kind, candidates[i].Detail = p.Kind.Token(), p.Detail
		} else {
			dir := path.Dir(rel)
			parents[dir] = append(parents[dir], i)
		}
	}
	for dir, group := range parents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := readDir(filepath.Join(wc, filepath.FromSlash(dir)))
		if err != nil {
			// Like gateProblem: an unreadable parent is not evidence of a collision.
			continue
		}
		// os.ReadDir returns sorted names. The first two distinct spellings
		// suffice to reproduce Collides' first non-identical sibling for any name.
		index := make(map[string][2]string, len(entries))
		for _, e := range entries {
			name := e.Name()
			key := portablepath.CollisionKey(name)
			pair := index[key]
			if pair[0] == "" {
				index[key] = [2]string{name, ""}
			} else if pair[1] == "" && pair[0] != name {
				index[key] = [2]string{pair[0], name}
			}
		}
		for _, i := range group {
			name := path.Base(candidates[i].Rel)
			pair := index[portablepath.CollisionKey(name)]
			other := pair[0]
			if other == name {
				other = pair[1]
			}
			if other != "" {
				candidates[i].Kind, candidates[i].Detail = portablepath.CaseCollision.Token(), other
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []UnportableName
	for _, candidate := range candidates {
		if candidate.Kind != "" {
			out = append(out, candidate)
		}
	}
	return out, nil
}

// UnportableSweepInterval is how often the derived list is recomputed when
// nothing has woken it. A refusal wakes it immediately, so this only bounds how
// long a stale entry can outlive the rename that fixed it.
const UnportableSweepInterval = 5 * time.Minute

// wakeUnportableSweep asks for a recomputation without blocking. The channel
// holds one slot: several refusals in a row need one sweep, not several.
func (s *Service) wakeUnportableSweep() {
	if s.unportableWake == nil {
		return
	}
	select {
	case s.unportableWake <- struct{}{}:
	default:
	}
}

// runUnportableSweep keeps the projection of refused names equal to the working
// copy. It runs beside the commit loop rather than inside it so a slow svn
// status on a large working copy cannot delay a publication.
func (s *Service) runUnportableSweep(ctx context.Context, wc string) {
	if s.OnUnportableNames == nil {
		return
	}
	sweep := func() {
		s.wcOpMu.Lock()
		names, err := s.UnportableNames(ctx, wc)
		s.wcOpMu.Unlock()
		if err != nil {
			// Not being able to look is not evidence that the problems are
			// gone. The previous list stands until a sweep succeeds; publishing
			// an empty one here would announce that everything is fine because
			// we failed to check.
			s.Logger.Debugf("bramka nazw: svn status: %v", err)
			return
		}
		s.OnUnportableNames(names)
	}
	sweep()
	ticker := time.NewTicker(UnportableSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.unportableWake:
			sweep()
		case <-ticker.C:
			sweep()
		}
	}
}
