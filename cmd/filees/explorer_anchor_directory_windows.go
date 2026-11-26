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
	after   string
	cache   *anchorManifestCache
	indexed []anchorRemoteNode
	order   []string
	sorted  []anchorRemoteNode
}

func (r *anchorTreeRefresh) directoryCursor() *anchorDirectoryCursor {
	return &anchorDirectoryCursor{cache: &r.cache}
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
	// Immutable data; reuse the index only for that exact decoded slice.
	if len(tree.Nodes) == 0 || len(cursor.indexed) != len(tree.Nodes) || &cursor.indexed[0] != &tree.Nodes[0] {
		cursor.order, err = anchorDirectoryOrder(tree.Nodes)
		if err != nil {
			return err
		}
		cursor.sorted = append([]anchorRemoteNode(nil), tree.Nodes...)
		sort.Slice(cursor.sorted, func(i, j int) bool { return cursor.sorted[i].Path < cursor.sorted[j].Path })
		cursor.indexed = tree.Nodes
	}
	dirs := cursor.order
	if cursor.cache == nil || cursor.cache.tree.Schema == "" {
		defer func() { cursor.indexed, cursor.sorted, cursor.order = nil, nil, nil }()
	}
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
	for index := start; index < len(dirs) && index < start+8; index++ {
		dir := dirs[index]
		// This cursor records attempts, not successful confirmations. A stale
		// or unreadable directory must not starve siblings; a later cycle retries
		// it with fresh evidence and no inferred acknowledgement.
		cursor.after = dir
		nodes, selectionErr := anchorDirectorySelection(cursor.sorted, dir)
		// Oversized trees remain pending. In particular, do not leave an old
		// clean marker in place just because this turn cannot prove all children.
		oversized := selectionErr != nil
		paths := []string{dir}
		for _, n := range nodes {
			paths = append(paths, n.Path)
		}
		states := make(map[string]cfapiAnswer, len(paths))
		turn, cancel := context.WithTimeout(ctx, 2*time.Second)
		a, e := m.call(turn, strings.Join(paths, "\n")+"\n", "tree-states", "--root", record.LocalPath)
		cancel()
		if e != nil || !a.OK || len(a.States) != len(paths) {
			return errors.New("directory metadata unavailable")
		}
		for i, s := range a.States {
			states[paths[i]] = s
		}
		parent := states[dir]
		if !parent.OK || !parent.Directory {
			return errors.New("directory metadata unavailable")
		}
		if dir != "." {
			pos := sort.Search(len(cursor.sorted), func(i int) bool { return cursor.sorted[i].Path >= dir })
			if pos == len(cursor.sorted) || cursor.sorted[pos].Path != dir || !anchorDirectoryStateMatches(cursor.sorted[pos], parent) {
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
		turn, cancel = context.WithTimeout(ctx, 2*time.Second)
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
