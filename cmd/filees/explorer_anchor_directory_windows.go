//go:build windows && !nocfapi

package main

import (
	"context"
	"errors"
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
		parent := observed[dir]
		states := observed // singleton probe: no second allocation for a large tree
		if len(observed) != 1+len(nodes) {
			states = make(map[string]cfapiAnswer, len(nodes)+1)
			states[dir] = parent
			for _, n := range nodes {
				states[n.Path] = observed[n.Path]
			}
		}
		if !parent.OK || !parent.Directory {
			return errors.New("directory metadata unavailable")
		}
		if dir != "." {
			pos := sort.Search(len(index.sorted), func(i int) bool { return index.sorted[i].Path >= dir })
			if pos == len(index.sorted) || index.sorted[pos].Path != dir || !anchorDirectoryStateMatches(index.sorted[pos], parent) {
				return errors.New("directory manifest identity changed")
			}
		}
		clean := !oversized
		for _, n := range nodes {
			if !anchorDirectoryStateMatches(n, states[n.Path]) || !states[n.Path].InSync {
				clean = false
				break
			}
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
		confirm := func(rows []client.StatusEntry) error {
			clean = clean && anchorDirectorySVNClean(record.LocalPath, dir, rows, states)
			// Even an already-green parent needs the helper's complete physical
			// listing proof: SVN can omit children below an unversioned folder.
			if !clean && !parent.InSync {
				return nil
			}
			if e := m.currentReleaseRecord(record); e != nil {
				return e
			}
			return bridge.setDirectoryState(turn, dir, parent, clean, nodes, states)
		}
		if oversized {
			// Clearing only the parent needs no descendant publication proof,
			// but must still share the real WC writer guard and lifecycle fence.
			err = repo.WithLocalMetadataGuard(turn, func() error { return confirm(nil) })
		} else {
			err = repo.WithLocalSubtreeStatus(turn, dir, confirm)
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
