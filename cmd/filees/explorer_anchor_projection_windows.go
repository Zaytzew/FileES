//go:build windows && !nocfapi

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"filees/pkg/client"
	"filees/pkg/commit"
	"filees/pkg/config"
	"filees/pkg/localrepo"
)

func wireAnchorProjection(p *daemonProvisioner, m *anchorManager) {
	p.projectAnchorWorkItem = m.projectSVNWorkItem
	p.completeAnchorWorkItems = m.completeSVNWorkItems
}

func anchorReprojectionPath(root string) string {
	return filepath.Join(root, ".filees", "anchor-reprojection.json")
}

func (m *anchorManager) enterProjectionIntent(ctx context.Context, repo config.Repo) (func(), error) {
	m.mu.Lock()
	connection := m.running[anchorKey(localrepo.Record{ServerID: repo.ServerID, RepoID: repo.ID})]
	m.mu.Unlock()
	return m.enterRecoveryIntent(ctx, repo.ServerID+"\x00"+repo.ID+"\x00"+repo.LocalPath, connection.providerCtx)
}

// This is not reachable through a public IPC verb or Explorer's delete
// coordinator. The native child invokes it under the existing WC writer.
// Never wait for that writer again, call SVN, or grant a new remote delete.
func (m *anchorManager) projectSVNWorkItem(ctx context.Context, repo config.Repo, request client.ProjectionRemoval) error {
	if !repo.Anchor || request.Root != filepath.ToSlash(repo.LocalPath) && !strings.EqualFold(filepath.Clean(request.Root), filepath.Clean(repo.LocalPath)) || m.lifecycle == nil {
		return errors.New("SVN projection attachment differs")
	}
	if !m.virtualEnabled(repo.ServerID) {
		return errors.New("SVN projection virtual folders are disabled")
	}
	// Opposite lock ordering is intentional only with NONBLOCKING admission:
	// an explicit action may hold intent while waiting for this WC writer.
	leave, err := m.enterProjectionIntent(ctx, repo)
	if err != nil {
		return err
	}
	defer leave()
	record, err := m.svnProjectionRecord(repo)
	if err != nil {
		return err
	}
	return m.projectSVNWorkItemHeld(ctx, record, request)
}

func (m *anchorManager) svnProjectionRecord(repo config.Repo) (localrepo.Record, error) {
	var record localrepo.Record
	if !repo.Anchor || m.lifecycle == nil || !m.virtualEnabled(repo.ServerID) {
		return record, errors.New("SVN projection attachment is not enabled")
	}
	for _, current := range m.lifecycle.List() {
		if current.State == localrepo.StateAttached && current.Anchor && current.ServerID == repo.ServerID && current.RepoID == repo.ID && current.LocalPath == repo.LocalPath && current.RepoURL == repo.RepoURL {
			if record.OperationID != "" {
				return record, errors.New("ambiguous projection attachment")
			}
			record = current
		}
	}
	if record.OperationID == "" || m.currentReleaseRecord(record) != nil || commit.HasPendingLocalTransaction(record.LocalPath) {
		return record, errors.New("SVN projection attachment is not available")
	}
	return record, nil
}

func (m *anchorManager) projectSVNWorkItemHeld(ctx context.Context, record localrepo.Record, request client.ProjectionRemoval) error {
	m.mu.Lock()
	connection := m.running[anchorKey(record)]
	m.mu.Unlock()
	if connection.ctx == nil || connection.ctx.Err() != nil || connection.providerCtx == nil || connection.providerCtx.Err() != nil || connection.bridge == nil || connection.repoURL != record.RepoURL || connection.root != record.LocalPath {
		return fmt.Errorf("%w: SVN projection provider is not connected", commit.ErrLocalStatusBusy)
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(connection.providerCtx, cancel)
	defer func() { stop(); cancel() }()
	guards, root, err := guardAnchorMoveState(record)
	if err != nil {
		return err
	}
	defer closeAnchorReleaseGuards(guards)
	parents, err := guardAnchorReleaseDirectories(filepath.Dir(filepath.Join(record.LocalPath, filepath.FromSlash(request.Path))), record.LocalPath)
	if err != nil {
		return err
	}
	defer closeAnchorReleaseGuards(parents)
	tree, err := loadAnchorRemoteTree(record, root)
	if err != nil {
		return err
	}
	m.obstructedWork.Delete(record.OperationID)
	if request.Ordinary {
		if err := rememberSVNProjection(record, root, tree, request); err != nil {
			return err
		}
		m.obstructedWork.Store(record.OperationID, projectionObstruction{Root: root, Path: request.Path, FileID: request.FileID})
		return client.NewProjectionConflict(tree.Revision, []client.ProjectionConflict{{Path: request.Path, Reason: client.ProjectionOrdinary}})
	}
	state, err := inspectAnchorDeleteFileState(ctx, m.helper, record.LocalPath, request.Path)
	if err != nil {
		return err
	}
	rel, revision, size, valid := parseAnchorRemoteIdentity(state.Identity)
	retain := anchorProjectionRetainState(state)
	local := anchorProjectionLocalState(state)
	if state.Local && !local {
		return errors.New("SVN recovery: local file is dirty, partial or lacks complete metadata; bytes retained")
	}
	if local {
		// A local marker is not a legacy relative path. Retention is not
		// deletion authority; bind provenance below before sending its ACK.
		rel, revision, size, valid = request.Path, tree.Revision, *state.Size, true
	}
	if !valid || rel != request.Path || revision > tree.Revision || state.FileID != request.FileID || (!anchorDeleteRemoteState(state, state.Identity) && !retain && !local) {
		return fmt.Errorf("SVN projection refused: identity_valid=%t path_matches=%t revision=%d bound_revision=%d file_id_matches=%t placeholder=%t local=%t in_sync=%t on_disk=%d modified=%d metrics_known=%t",
			valid, rel == request.Path, revision, tree.Revision, state.FileID == request.FileID, state.Placeholder, state.Local, state.InSync, state.OnDisk, state.Modified, state.sizesKnown)
	}
	var selected *anchorRemoteNode
	for i := range tree.Nodes {
		node := &tree.Nodes[i]
		if node.Path == request.Path && node.Kind == "file" && node.Size == size {
			selected = node
		}
	}
	if selected == nil {
		if local {
			// The local marker carries no historical path. Only the live native
			// request binds this object to the obstructed removal. Keep it
			// in place until the owner confirms a separate, verified copy.
			m.obstructedWork.Store(record.OperationID, projectionObstruction{Root: root, Path: request.Path, FileID: request.FileID, LocalPlaceholder: true})
			return client.NewProjectionConflict(tree.Revision, []client.ProjectionConflict{{Path: request.Path, Reason: client.ProjectionUnlistedLocal}})
		}
		return errors.New("SVN projection path is absent from the bound manifest")
	}
	// This ACK only retains the exact resident object. Historical points may
	// predate delivery receipts; requiring one here deadlocks SVN before its
	// queue can drain. Completion still verifies provenance/BASE or reports a
	// retained-file decision. This grants no deletion or publication authority.
	// A durable hint is NOT deletion authority. It only forces the existing
	// remote-tree observer to recreate this entry after successful SVN replay,
	// even if the server revision is unchanged. Keep the canonical tree intact.
	if err := rememberSVNProjection(record, root, tree, request); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	command := "recovery-remove"
	if retain {
		command = "recovery-retain"
	}
	if local {
		command = "recovery-retain-local"
	}
	err = connection.bridge.connectedCommand(ctx, command, "tree-set", request.Path, state.Identity,
		strconv.FormatInt(size, 10), request.FileID, state.USN)
	return anchorProjectionProviderResult(err)
}

func rememberSVNProjection(record localrepo.Record, root anchorReleaseFileID, tree anchorRemoteTree, request client.ProjectionRemoval) error {
	hints, err := loadAnchorRemoteTreeAt(record, root, anchorReprojectionPath(record.LocalPath))
	if os.IsNotExist(err) {
		hints = tree
		hints.Nodes = nil
		err = nil
	}
	if err != nil {
		return err
	}
	if tree.Revision > hints.Revision {
		hints.Revision = tree.Revision
	}
	seen := make(map[string]bool, len(hints.Nodes))
	for _, node := range hints.Nodes {
		seen[node.Path] = true
	}
	for _, node := range tree.Nodes {
		if !seen[node.Path] && (node.Path == request.Path || node.Kind == "dir" && strings.HasPrefix(request.Path, node.Path+"/")) {
			hints.Nodes = append(hints.Nodes, node)
		}
	}
	if err := validateAnchorRemoteNodes(hints.Nodes); err != nil {
		return err
	}
	hints.Projection = request.Operation + ":" + strconv.FormatUint(uint64(request.Sequence), 10)
	return saveAnchorRemoteTreeAt(record, hints, anchorReprojectionPath(record.LocalPath))
}

func anchorProjectionProviderResult(err error) error {
	if anchorProviderFetchBusy(err) {
		return fmt.Errorf("%w: SVN projection waits for an active file transfer: %v", commit.ErrLocalStatusBusy, err)
	}
	return err
}

// This is retention evidence, NEVER deletion/content publication proof. SVN
// has already removed BASE for an old sparse file-remove; keep downloaded
// ranges rather than guessing their old pristine hash or discarding them.
func anchorProjectionRetainState(s anchorDeleteFileState) bool {
	_, revision, size, valid := parseAnchorRemoteIdentity(s.Identity)
	usn, err := strconv.ParseInt(s.USN, 10, 64)
	return valid && revision > 0 && s.sizesKnown && s.OK && s.Placeholder && !s.Directory && !s.Local && s.InSync &&
		s.OnDisk > 0 && s.OnDisk <= size && s.Modified == 0 && s.Size != nil && *s.Size == size && err == nil && usn > 0 && strconv.FormatInt(usn, 10) == s.USN
}

// The service still owns its writer and pending fence. Restore the pinned
// virtual view before allowing watcher checkpoints. Local reconciliation
// reuses the HELD service writer (never a locking Service method) and runs
// before intent admission; hints remain for the subsequent HEAD refresh.
func (m *anchorManager) completeSVNWorkItems(ctx context.Context, repo config.Repo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := os.Lstat(anchorReprojectionPath(repo.LocalPath)); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if err := m.reconcileSVNProjectionLocals(ctx, repo); err != nil {
		return err
	}
	leave, err := m.enterProjectionIntent(ctx, repo)
	if err != nil {
		return err
	}
	defer leave()
	record, err := m.svnProjectionRecord(repo)
	if err != nil {
		return err
	}
	guards, root, err := guardAnchorMoveState(record)
	if err != nil {
		return err
	}
	defer closeAnchorReleaseGuards(guards)
	// SVN has drained its queue. Any earlier ordinary obstruction is now stale.
	m.obstructedWork.Delete(record.OperationID)
	hints, err := loadAnchorRemoteTreeAt(record, root, anchorReprojectionPath(record.LocalPath))
	if err != nil {
		return err
	}
	if len(hints.Nodes) == 0 {
		return nil
	}
	tree, err := loadAnchorRemoteTree(record, root)
	if err != nil {
		return err
	}
	m.mu.Lock()
	connection := m.running[anchorKey(record)]
	m.mu.Unlock()
	if connection.ctx == nil || connection.ctx.Err() != nil || connection.providerCtx == nil || connection.providerCtx.Err() != nil || connection.bridge == nil || connection.root != record.LocalPath || connection.repoURL != record.RepoURL {
		return fmt.Errorf("%w: SVN reprojection provider is not connected", commit.ErrLocalStatusBusy)
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(connection.providerCtx, cancel)
	defer func() { stop(); cancel() }()
	wanted := make(map[string]bool, len(hints.Nodes))
	for _, node := range hints.Nodes {
		wanted[node.Path] = true
	}
	for _, change := range anchorTreeChanges(nil, tree.Nodes) {
		node := change.node
		if !wanted[node.Path] {
			continue
		}
		parents, err := guardAnchorReleaseDirectories(filepath.Dir(filepath.Join(record.LocalPath, filepath.FromSlash(node.Path))), record.LocalPath)
		if err != nil {
			return err
		}
		kind, size := "f", node.Size
		if node.Kind == "dir" {
			kind, size = "d", 0
		}
		if _, statErr := os.Lstat(filepath.Join(record.LocalPath, filepath.FromSlash(node.Path))); node.Kind == "file" && statErr == nil {
			state, inspectErr := inspectAnchorDeleteFileState(ctx, m.helper, record.LocalPath, node.Path)
			if inspectErr != nil {
				closeAnchorReleaseGuards(parents)
				return inspectErr
			}
			if state.Local {
				if err := anchorProjectionLocalProof(record, node, state); err != nil {
					closeAnchorReleaseGuards(parents)
					return err
				}
				err = connection.bridge.connectedCommand(ctx, "recovery-retain-local", "tree-set", node.Path, state.Identity, strconv.FormatInt(size, 10), state.FileID, state.USN)
				closeAnchorReleaseGuards(parents)
				if err != nil {
					return anchorProjectionProviderResult(err)
				}
				continue
			}
		}
		err = connection.bridge.connectedCommand(ctx, "tree-set", "tree-set", node.Path, kind, strconv.FormatInt(size, 10), "", node.Identity, "0")
		closeAnchorReleaseGuards(parents)
		// An ordinary/dirty directory is a retained container, never a
		// permission to replace local data or erase its children.
		if err != nil && !(node.Kind == "dir" && strings.HasSuffix(err.Error(), "0x00000001")) {
			return anchorProjectionProviderResult(err)
		}
	}
	return ctx.Err()
}
