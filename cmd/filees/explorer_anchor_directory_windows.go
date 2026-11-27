//go:build windows && !nocfapi

package main

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"filees/pkg/client"
	"filees/pkg/commit"
	"filees/pkg/localrepo"
	"golang.org/x/sys/windows"
)

type anchorDirectoryCursor struct {
	solo  int // isolate a failed group on the next attempts; no cached status
	after string
	cache *anchorManifestCache
}

type anchorDirectoryIndex struct {
	order  []string
	sorted []anchorRemoteNode
}

func (r *anchorTreeRefresh) directoryCursor() *anchorDirectoryCursor {
	r.cache.pool = &largeAnchorManifests
	return &anchorDirectoryCursor{cache: &r.cache}
}

func (c *anchorDirectoryCursor) close() {
	if c.cache != nil {
		c.cache.clear()
	}
}

func (m *anchorManager) refreshDirectoryStates(ctx context.Context, record localrepo.Record, bridge *anchorBridge, cursor *anchorDirectoryCursor) error {
	snapshot, unlock, err := m.lockObservation(record, bridge, nil)
	if err != nil {
		return err
	}
	// The deferred closure follows the currently held short section only.
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	if err = m.currentReleaseRecord(record); err != nil {
		return err
	}
	if commit.HasPendingLocalMutation(record.LocalPath) {
		return commit.LocalMutationPendingError(record.LocalPath)
	}
	guards, err := guardAnchorReleaseDirectories(record.LocalPath, record.LocalPath)
	if err != nil {
		return err
	}
	var root windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(guards[len(guards)-1], &root); err != nil {
		closeAnchorReleaseGuards(guards)
		return err
	}
	tree, err := readAnchorManifest(record, anchorReleaseID(root), anchorTreePath(record.LocalPath), cursor.cache)
	closeAnchorReleaseGuards(guards)
	unlock()
	unlock = nil
	if err != nil {
		return err
	}
	// The index belongs to the validated cache entry, never to the cursor.
	// Keep a local reference while the second proof reopens the manifest.
	var index *anchorDirectoryIndex
	if cursor.cache != nil {
		index = cursor.cache.index
	}
	if index == nil {
		index = &anchorDirectoryIndex{}
		index.order, err = anchorDirectoryOrder(tree.Nodes)
		if err != nil {
			return err
		}
		index.sorted = append([]anchorRemoteNode(nil), tree.Nodes...)
		sort.Slice(index.sorted, func(i, j int) bool { return index.sorted[i].Path < index.sorted[j].Path })
		if cursor.cache != nil && cursor.cache.tree.Schema != "" {
			cursor.cache.index = index
		}
	}
	dirs := index.order
	repo := m.repos(record.ServerID, record.RepoID)
	if repo == nil {
		return errors.New("directory writer unavailable")
	}
	start := 0
	for i, dir := range dirs {
		if dir == cursor.after {
			start = i + 1
			break
		}
	}
	until := time.Now().Add(500 * time.Millisecond)
	end := min(len(dirs), start+8)
	var observed map[string]cfapiAnswer // turn-local; never evidence for another pass
	for i := start; i < end; i++ {
		dir := dirs[i]
		previous, startIndex := cursor.after, i
		// This cursor records attempts, not successful confirmations. A stale
		// or unreadable directory must not starve siblings; a later cycle retries
		// it with fresh evidence and no inferred acknowledgement.
		cursor.after = dir
		nodes, selectionErr := anchorDirectorySelection(index.sorted, dir)
		// Oversized trees remain pending. In particular, do not leave an old
		// clean marker in place just because this turn cannot prove all children.
		oversized := selectionErr != nil
		if !anchorDirectoryCanReuse(observed, dir, nodes) {
			paths := anchorDirectoryProbePaths(index.sorted, dirs[i:end], nodes, oversized)
			turn, cancel := context.WithTimeout(ctx, 2*time.Second)
			a, e := m.call(turn, strings.Join(paths, "\n")+"\n", "tree-states", "--root", record.LocalPath)
			cancel()
			if e != nil || !a.OK || len(a.States) != len(paths) {
				return errors.New("directory metadata unavailable")
			}
			observed = make(map[string]cfapiAnswer, len(paths))
			for j, s := range a.States {
				observed[paths[j]] = s
			}
		}
		// Look ahead only within this already-probed group. Each directory still
		// needs its own complete CFAPI evidence and its own native ACK.
		type proof struct {
			dir    string
			nodes  []anchorRemoteNode
			parent cfapiAnswer
			clean  bool
		}
		group := make([]proof, 0, 4)
		var targets []string
		for j := i; j < end && j-i < 4; j++ {
			target := dirs[j]
			children := nodes
			if j != i {
				if cursor.solo > 0 || oversized || dir == "." || target == "." || path.Dir(target) != path.Dir(dir) {
					break
				}
				var e error
				children, e = anchorDirectorySelection(index.sorted, target)
				if e != nil || !anchorDirectoryCanReuse(observed, target, children) {
					break
				}
			}
			parent := observed[target]
			valid := parent.OK && parent.Directory
			if valid && target != "." {
				pos := sort.Search(len(index.sorted), func(k int) bool { return index.sorted[k].Path >= target })
				valid = pos < len(index.sorted) && index.sorted[pos].Path == target && anchorDirectoryStateMatches(index.sorted[pos], parent)
			}
			if !valid {
				if j == i {
					return errors.New("directory metadata or manifest identity changed")
				}
				break
			}
			clean := !oversized
			for _, n := range children {
				if !anchorDirectoryStateMatches(n, observed[n.Path]) || !observed[n.Path].InSync {
					clean = false
					break
				}
			}
			group = append(group, proof{target, children, parent, clean})
			targets = append(targets, target)
		}
		// Observation and writer/ACK have separate bounded deadlines. No WC
		// writer is held during metadata reads; the native proof rechecks USNs.
		_, unlock, err = m.lockObservation(record, bridge, &snapshot)
		if err != nil {
			return err
		}
		currentTree, e := readAnchorManifest(record, anchorReleaseID(root), anchorTreePath(record.LocalPath), cursor.cache)
		if e != nil || !reflect.DeepEqual(tree, currentTree) {
			return errors.New("directory observation baseline changed")
		}
		turn, cancel := context.WithTimeout(ctx, 2*time.Second)
		// The service writer covers FileES, not external SVN clients. These
		// hints can only invalidate a real recursive read, never authorize one.
		stamp := func() [3]anchorMetadataStamp {
			db := filepath.Join(record.LocalPath, ".svn", "wc.db")
			return [3]anchorMetadataStamp{anchorMetadataHint(db), anchorMetadataHint(db + "-wal"), anchorMetadataHint(db + "-journal")}
		}
		var baseline [3]anchorMetadataStamp
		if len(group) > 1 {
			baseline = stamp()
		}
		entered := false
		confirm := func(rows []client.StatusEntry) error {
			parts := [][]client.StatusEntry{rows}
			if len(group) > 1 {
				var e error
				parts, e = anchorSiblingStatusRows(targets, rows)
				if e != nil {
					return e
				}
			}
			entered = true
			for k, p := range group {
				if k > 0 && !time.Now().Before(until) {
					break
				}
				if e := turn.Err(); e != nil {
					return e
				}
				if len(group) > 1 {
					if baseline[0] == (anchorMetadataStamp{}) || stamp() != baseline || commit.HasPendingLocalMutation(record.LocalPath) {
						cursor.solo = len(group) - k
						if k == 0 {
							cursor.after = previous
						}
						return errors.New("sibling observation invalidated")
					}
					if k > 0 {
						current, e := readAnchorManifest(record, anchorReleaseID(root), anchorTreePath(record.LocalPath), cursor.cache)
						if e != nil || !reflect.DeepEqual(tree, current) {
							return errors.New("directory observation baseline changed")
						}
					}
				}
				cursor.after = p.dir
				i = startIndex + k
				clean := p.clean && anchorDirectorySVNClean(record.LocalPath, p.dir, parts[k], observed)
				if !clean && !p.parent.InSync {
					continue
				}
				if e := m.currentReleaseRecord(record); e != nil {
					return e
				}
				if e := bridge.setDirectoryState(turn, p.dir, p.parent, clean, p.nodes, observed); e != nil {
					return e
				}
			}
			return nil
		}
		if oversized {
			err = repo.WithLocalMetadataGuard(turn, func() error { return confirm(nil) })
		} else {
			err = repo.WithLocalSubtreeStatus(turn, targets, confirm)
		}
		if err != nil && len(group) > 1 && !entered {
			// A failed combined read proves nothing. Retry one by one on a
			// later turn so an unreadable sibling cannot starve a healthy one.
			cursor.solo = len(group)
			cursor.after = previous
		} else if len(group) == 1 && cursor.solo > 0 {
			cursor.solo--
		}
		cancel()
		unlock()
		unlock = nil
		if err != nil {
			return err
		}
		if !time.Now().Before(until) {
			return nil
		}
	}
	if cursor.after == "." {
		cursor.after = ""
	}
	return ctx.Err()
}
