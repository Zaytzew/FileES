//go:build !nocfapi

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filees/pkg/client"
	"filees/pkg/cloudfiles"
	"filees/pkg/commit"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"filees/pkg/talk"
)

// A bounded metadata observer, not a second synchronizer. It reads
// local availability/USN and SVN status; the connected helper compares the
// token before updating local metadata. The remote pass has its own schedule;
// neither pass hydrates bytes or publishes changes.
// Dirty files are never promoted on the absence of a status row or an error.
func (m *anchorManager) observeLocalStates(ctx context.Context, record localrepo.Record, bridge *anchorBridge) {
	period := m.stateEvery
	if period <= 0 {
		period = 3 * time.Second
	}
	cursor := ""
	remote := &anchorTreeRefresh{}
	directories := remote.directoryCursor()
	defer directories.close()
	var local anchorScanSchedule
	var dirDue time.Time
	db := filepath.Join(record.LocalPath, ".svn", "wc.db")
	var lastDB [2]anchorMetadataStamp
	var dbChanges uint64
	for ctx.Err() == nil {
		var generation uint64
		if m.repos != nil {
			if rs := m.repos(record.ServerID, record.RepoID); rs != nil {
				generation = rs.AnchorActivity()
			}
		}
		// External SVN commits/property changes need not produce a document
		// watcher event. Two metadata reads, never a recursive scan or SQL.
		stamp := [2]anchorMetadataStamp{anchorMetadataHint(db), anchorMetadataHint(db + "-wal")}
		if stamp != lastDB {
			lastDB = stamp
			dbChanges++
		}
		now := time.Now()
		more := false
		if local.begin(now, generation+dbChanges) {
			var failure error
			more = anchorLocalStateTurn(ctx, &cursor, func(batchCtx context.Context) error {
				failure = m.refreshLocalStatesDuring(batchCtx, ctx, record, bridge, &cursor)
				return failure
			})
			local.finish(time.Now(), period, more, failure)
			if !more && failure == nil {
				dirDue = time.Time{}
			}
		}
		// Remote work and the rotating directory cursor must not depend on
		// completion of a whole local scan (or constantly dirty large roots).
		m.refreshRemoteTree(ctx, record, bridge, remote)
		if !now.Before(dirDue) {
			_ = m.refreshDirectoryStates(ctx, record, bridge, directories)
			dirDue = time.Now().Add(time.Minute)
		}
		delay := period
		if more {
			delay = min(period, 250*time.Millisecond)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

type anchorMetadataStamp struct{ size, modified int64 }

func anchorMetadataHint(path string) anchorMetadataStamp {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return anchorMetadataStamp{}
	}
	return anchorMetadataStamp{info.Size(), info.ModTime().UnixNano()}
}

type anchorScanSchedule struct {
	last  uint64
	due   time.Time
	retry time.Duration
	pass  bool
}

func (s *anchorScanSchedule) begin(now time.Time, generation uint64) bool {
	if !s.pass && now.Before(s.due) && (s.retry != 0 || s.last == generation) {
		return false
	}
	if !s.pass && s.retry == 0 {
		s.last = generation // events arriving during a pass request another
	}
	return true
}

func (s *anchorScanSchedule) finish(now time.Time, period time.Duration, more bool, err error) {
	s.pass = more
	if err != nil {
		s.retry = min(time.Minute, max(period, 2*s.retry))
		s.due = now.Add(s.retry)
		return
	}
	s.retry = 0
	s.due = now.Add(5 * time.Minute)
}

// One turn starts at most eight batches within a 500 ms soft budget, releasing
// the WC guard between them. Each batch retains its own two-second deadline:
// do not shorten a metadata ACK just because an earlier batch used the budget.
// An unfinished pass continues after a short yield;
// completion or failure returns to the normal idle/backoff interval.
// Roll back only the failed batch, so a busy writer does not cost a full pass.
func anchorLocalStateTurn(ctx context.Context, cursor *string, refresh func(context.Context) error) bool {
	until := time.Now().Add(500 * time.Millisecond)
	for range 8 {
		before := *cursor
		if err := ctx.Err(); err != nil {
			return false
		}
		batchCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := refresh(batchCtx)
		cancel()
		if err != nil {
			*cursor = before
			return false
		}
		if *cursor == "" {
			return false
		}
		if !time.Now().Before(until) {
			return true
		}
	}
	return true
}

func (m *anchorManager) refreshLocalStates(ctx context.Context, record localrepo.Record, bridge *anchorBridge, cursor *string) error {
	return m.refreshLocalStatesDuring(ctx, ctx, record, bridge, cursor)
}

// Metadata has a short independent deadline. Initial delivery proof may need
// a pinned network reference/full hash and must hold neither lifecycle nor WC
// writer locks. After proof, reacquire admission for the bounded status/ACK batch:
// a slow earlier phase must not leave a nearly expired native write context.
func (m *anchorManager) refreshLocalStatesDuring(metadataCtx, lifetimeCtx context.Context, record localrepo.Record, bridge *anchorBridge, cursor *string) error {
	before := *cursor
	complete := false
	defer func() {
		if !complete {
			*cursor = before
		}
	}()
	snapshot, candidates, paths, err := m.readLocalStateBatch(metadataCtx, record, bridge, cursor, func(paths []string) ([]cfapiAnswer, error) {
		answer, err := m.call(metadataCtx, strings.Join(paths, "\n")+"\n", "file-states", "--root", record.LocalPath)
		if err != nil || !answer.OK {
			return nil, errors.New("local metadata batch unavailable")
		}
		return answer.States, nil
	})
	if err != nil {
		return err
	}
	if lifetimeCtx.Err() != nil || len(paths) == 0 {
		complete = lifetimeCtx.Err() == nil
		return lifetimeCtx.Err()
	}
	_, leave, err := m.lockObservation(record, bridge, &snapshot)
	if err != nil {
		return err
	}
	leave()
	verified, err := m.verifyLocalStateCandidates(lifetimeCtx, record, candidates)
	if err != nil {
		return err
	}
	// Keep one SVN status query per metadata batch (at most 64 paths).
	// Splitting it into tiny groups repeats a native SVN process and WC scan
	// for each group, starving large working points despite fast helper ACKs.
	for first := 0; first < len(paths); first += 64 {
		_, leave, err := m.lockObservation(record, bridge, &snapshot)
		if err != nil {
			return err
		}
		if err == nil {
			statusCtx, cancel := context.WithTimeout(lifetimeCtx, 2*time.Second)
			err = m.applyLocalStates(statusCtx, record, bridge, candidates, paths[first:min(first+64, len(paths))], verified)
			cancel()
		}
		leave()
		if err != nil {
			return err
		}
	}
	complete = lifetimeCtx.Err() == nil
	return lifetimeCtx.Err()
}

// The limit applies even when every inspection fails. The cursor is a visited
// path in WalkDir order, not lexical order (directories sort differently).
func anchorLocalStateBatch(ctx context.Context, root string, cursor *string, probe func([]string) ([]cfapiAnswer, error)) (_ map[string]cfapiAnswer, _ []string, retErr error) {
	before := *cursor
	defer func() {
		if retErr != nil {
			*cursor = before // No complete metadata answer means no visited batch.
		}
	}()
	const batchLimit = 64
	candidates := make(map[string]cfapiAnswer, batchLimit)
	paths := make([]string, 0, batchLimit)
	fullPass := true
	resume := *cursor == ""
	err := filepath.WalkDir(root, func(abs string, entry fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.IsDir() {
			if entry.Name() == ".svn" || entry.Name() == ".filees" {
				return filepath.SkipDir
			}
			// Skip completed subtrees, but retain ancestors of the bookmark.
			// A file replaced by a directory must still expose its new children.
			if !resume && rel != "." && rel != *cursor && !strings.HasPrefix(*cursor, rel+"/") && !anchorWalkBefore(*cursor, rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if !resume {
			if !anchorWalkBefore(*cursor, rel) {
				return nil
			}
			resume = true // The bookmark itself may have been removed or renamed.
		}
		*cursor = rel
		if _, ok := cleanAnchorIdentity(rel); !ok {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		if cloudfiles.RecallsOnRead(info) {
			return nil
		}
		if !info.Mode().IsRegular() {
			// Windows may expose retained CFAPI files in subfolders as
			// ModeIrregular. Admit only the fully local FileES identity,
			// never generic reparse points, pipes or another provider.
			local := false
			if info.Mode()&fs.ModeIrregular != 0 {
				local, _ = cloudfiles.LocalState(abs)
			}
			if !local {
				return nil
			}
		}
		paths = append(paths, rel)
		if len(paths) == batchLimit {
			fullPass = false
			return filepath.SkipAll
		}
		return nil
	})
	if fullPass && err == nil {
		*cursor = ""
	}
	if err != nil || len(paths) == 0 {
		return candidates, nil, err
	}
	states, err := probe(paths)
	if err != nil {
		return candidates, nil, err
	}
	if len(states) != len(paths) {
		return candidates, nil, errors.New("local metadata batch length mismatch")
	}
	eligible := paths[:0]
	for i, rel := range paths {
		state := states[i]
		if !state.OK || state.Partial || state.USN == "" {
			continue
		}
		candidates[rel] = state
		eligible = append(eligible, rel)
	}
	return candidates, eligible, nil
}

// WalkDir sorts each directory's entries, then descends immediately. Compare
// components, not whole strings: "a/child" precedes "a.txt" in that order.
// Cut avoids allocating one slice per path visited while finding the cursor.
func anchorWalkBefore(a, b string) bool {
	for {
		partA, restA, moreA := strings.Cut(a, "/")
		partB, restB, moreB := strings.Cut(b, "/")
		if partA != partB {
			return partA < partB
		}
		if !moreA || !moreB {
			return !moreA && moreB
		}
		a, b = restA, restB
	}
}

func (m *anchorManager) confirmLocalStates(ctx context.Context, record localrepo.Record, bridge *anchorBridge, candidates map[string]cfapiAnswer, paths []string) error {
	verified, err := m.verifyLocalStateCandidates(ctx, record, candidates)
	if err != nil {
		return err
	}
	return m.applyLocalStates(ctx, record, bridge, candidates, paths, verified)
}

func (m *anchorManager) verifyLocalStateCandidates(ctx context.Context, record localrepo.Record, candidates map[string]cfapiAnswer) (map[string]bool, error) {
	if m.repos == nil {
		return nil, ipcserver.ErrDepthUnavailable
	}
	repo := m.repos(record.ServerID, record.RepoID)
	if repo == nil {
		return nil, ipcserver.ErrDepthUnavailable
	}
	// Legacy full remote files may still need a pinned reference/read-back.
	// Never perform that I/O while holding the WC writer/status mutex.
	verified := make(map[string]bool)
	for rel, state := range candidates {
		if !state.Placeholder || state.Local {
			continue
		}
		_, revision, _, valid := parseAnchorRemoteIdentity(state.Identity)
		if valid && revision == 0 {
			revision, _ = readAnchorSeedRevision(record.LocalPath)
		}
		if !valid || revision <= 0 {
			continue
		}
		proofCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err := m.verifyAnchorIntegrity(proofCtx, record, state.Identity, revision)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !errors.Is(err, commit.ErrLocalStatusBusy) {
				talk.With("anchor").Warnf("download integrity: %s: %v", rel, err)
			}
			continue
		}
		// Verification may have completed before a provider/daemon interruption,
		// leaving a full remote placeholder outside the sparse WC indefinitely.
		// Retry the existing pinned, byte-preserving adoption before local ACK.
		// Neither lifecycle nor status/writer mutex is held during this call.
		if m.observerMustYield() {
			return nil, commit.ErrLocalStatusBusy
		}
		adoptCtx, adoptCancel := context.WithTimeout(ctx, 2*time.Minute)
		if m.lifecycle != nil {
			err = m.anchorFetchAuthority(record)
		}
		if err == nil {
			err = repo.Adopt(adoptCtx, rel, revision)
		}
		adoptCancel()
		if err != nil {
			return nil, err // Retry the same observer batch; never discard its work.
		}
		verified[rel] = true
	}
	return verified, nil
}

func (m *anchorManager) applyLocalStates(ctx context.Context, record localrepo.Record, bridge *anchorBridge, candidates map[string]cfapiAnswer, paths []string, verified map[string]bool) error {
	if m.repos == nil {
		return ipcserver.ErrDepthUnavailable
	}
	repo := m.repos(record.ServerID, record.RepoID)
	if repo == nil {
		return ipcserver.ErrDepthUnavailable
	}
	// The commit service keeps its WC operation lock from status until the
	// helper ACK (or its confirmed exit). USN guards bytes, not SVN properties.
	return repo.WithLocalStatus(ctx, paths, func(rows []client.StatusEntry) error {
		for _, row := range rows {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			rel := filepath.ToSlash(row.Path)
			if filepath.IsAbs(row.Path) {
				local, err := filepath.Rel(record.LocalPath, row.Path)
				if err != nil {
					continue
				}
				rel = filepath.ToSlash(local)
			}
			state, found := candidates[rel]
			if !found {
				continue
			}
			clean, local := anchorSVNLocalState(row)
			if !local {
				continue
			} // An unadopted/new placeholder is not a local WC file.
			if state.Placeholder && !state.Local {
				if !verified[rel] {
					continue
				} // Preserve unexplained bytes, never mark them Local.
			}
			if state.Local && !clean && !state.InSync {
				continue // Do not rewrite unchanged pending metadata every cycle.
			}
			if state.Local && state.InSync {
				if clean {
					continue
				}
			}
			_ = bridge.setLocalState(ctx, rel, state.USN, clean)
		}
		return ctx.Err()
	})
}

func anchorSVNLocalState(row client.StatusEntry) (clean, local bool) {
	switch row.Item {
	case "normal", "modified", "replaced", "conflicted":
		local = true
	default:
		return false, false
	}
	props := strings.TrimSpace(row.Props)
	return row.Item == "normal" && !row.Conflicted && (props == "none" || props == "normal"), local
}
