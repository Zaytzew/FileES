//go:build windows && !nocfapi

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"filees/pkg/client"
	"filees/pkg/commit"
	"filees/pkg/config"
	"filees/pkg/localrepo"
	"golang.org/x/sys/windows"
)

func anchorProjectionLocalState(s anchorDeleteFileState) bool {
	usn, err := strconv.ParseInt(s.USN, 10, 64)
	return s.OK && s.sizesKnown && s.Placeholder && s.Local && s.Identity == "filees.local/v1" &&
		!s.Directory && !s.Partial && s.InSync && s.Modified == 0 && s.Size != nil &&
		*s.Size >= 0 && s.OnDisk == *s.Size && err == nil && usn > 0 && strconv.FormatInt(usn, 10) == s.USN
}

// Initial delivery proves provenance, NOT that current bytes can be discarded.
// The only authority this gives the work queue is to KEEP this exact object.
func anchorProjectionLocalProof(record localrepo.Record, node anchorRemoteNode, state anchorDeleteFileState) error {
	rel, revision, size, valid := parseAnchorRemoteIdentity(node.Identity)
	proof, err := commit.ReadAnchorIntegrity(record.LocalPath, node.Path)
	if !anchorProjectionLocalState(state) || !valid || revision < 1 || rel != node.Path || size != node.Size ||
		state.Size == nil || *state.Size != node.Size || err != nil || proof.Phase != "verified" ||
		proof.Path != node.Path || proof.URL != record.RepoURL || proof.Identity != node.Identity ||
		proof.Revision != revision || proof.Size != node.Size || proof.FileID != state.FileID {
		return errors.New("SVN recovery: local file lacks matching delivery provenance; bytes retained")
	}
	return nil
}

type anchorProjectionLocalClient interface {
	client.Client
	HistoryRepositoryUUID(context.Context, string) (string, error)
	UpdateAdoptPath(context.Context, string, string, int64) (string, error)
	client.LocalFileDeletePreflighter
}

// Called only AFTER native cleanup/update under the existing service writer.
// No recursive Service.Adopt/WithLocalStatus and no global intent across I/O.
// Adoption preserves the existing bytes. Only exact HEAD BASE content may
// release the recovery fence; differences remain blocked, never auto-added.
func (m *anchorManager) reconcileSVNProjectionLocals(ctx context.Context, repo config.Repo) error {
	leave, err := m.enterObserverIntent()
	if err != nil {
		return err
	}
	record, err := m.svnProjectionRecord(repo)
	var hints anchorRemoteTree
	if err == nil {
		guards, root, e := guardAnchorMoveState(record)
		if e != nil {
			err = e
		} else {
			hints, err = loadAnchorRemoteTreeAt(record, root, anchorReprojectionPath(record.LocalPath))
			closeAnchorReleaseGuards(guards)
		}
	}
	leave()
	if err != nil {
		return err
	}
	var locals []anchorRemoteNode
	var conflicts []client.ProjectionConflict
	for _, node := range hints.Nodes {
		if node.Kind != "file" {
			continue
		}
		if _, e := os.Lstat(filepath.Join(record.LocalPath, filepath.FromSlash(node.Path))); os.IsNotExist(e) {
			continue
		} else if e != nil {
			return e
		}
		state, e := inspectAnchorDeleteFileState(ctx, m.helper, record.LocalPath, node.Path)
		if e != nil {
			return e
		}
		if !state.Local {
			continue
		}
		if e = anchorProjectionLocalProof(record, node, state); e != nil {
			conflicts = append(conflicts, client.ProjectionConflict{Path: node.Path, Reason: client.ProjectionUnverified})
			continue
		}
		locals = append(locals, node)
	}
	if len(locals) == 0 {
		if len(conflicts) > 0 {
			return client.NewProjectionConflict(0, conflicts)
		}
		return nil
	}
	svn, err := m.svn(record.ServerID)
	if err != nil {
		return err
	}
	reader, ok := svn.(anchorProjectionLocalClient)
	if !ok {
		return errors.New("SVN recovery: local reconciliation is unavailable")
	}
	if err = m.anchorFetchAuthority(record); err != nil {
		return err
	}
	revision, err := reader.Revision(ctx, record.RepoURL)
	if err != nil {
		return err
	}
	if revision < hints.Revision {
		return errors.New("SVN recovery: server revision regressed")
	}
	nodes, err := m.readRemoteTree(ctx, record, revision, false)
	if err != nil {
		return err
	}
	wanted := make(map[string]anchorRemoteNode, len(nodes))
	for _, node := range nodes {
		wanted[node.Path] = node
	}
	uuid, err := reader.HistoryRepositoryUUID(ctx, record.RepoURL)
	if err != nil {
		return err
	}
	for _, node := range locals {
		target, exists := wanted[node.Path]
		if reason := anchorProjectionDifference(node, target, exists); reason != "" {
			conflicts = append(conflicts, client.ProjectionConflict{Path: node.Path, Reason: reason})
			continue
		}
		if err = m.anchorFetchAuthority(record); err != nil {
			return err
		}
		guards, root, err := guardAnchorMoveState(record)
		if err != nil {
			return err
		}
		currentHints, err := loadAnchorRemoteTreeAt(record, root, anchorReprojectionPath(record.LocalPath))
		if err == nil && currentHints.Projection != hints.Projection {
			err = errors.New("SVN recovery: projection generation changed")
		}
		if err == nil {
			err = m.reconcileSVNProjectionLocal(ctx, record, node, reader, revision, uuid)
		}
		closeAnchorReleaseGuards(guards)
		if err != nil {
			var decision *client.ProjectionConflictError
			if errors.As(err, &decision) {
				conflicts = append(conflicts, decision.Files...)
				continue
			}
			return err
		}
	}
	if len(conflicts) > 0 {
		return client.NewProjectionConflict(revision, conflicts)
	}
	return ctx.Err()
}

func anchorProjectionDifference(local, remote anchorRemoteNode, exists bool) string {
	if !exists {
		return client.ProjectionRemoteDeleted
	}
	if remote.Kind != "file" || remote.Size != local.Size {
		return client.ProjectionRemoteChanged
	}
	return "" // Equal size is NOT a byte proof; caller still verifies SVN BASE.
}

func (m *anchorManager) reconcileSVNProjectionLocal(ctx context.Context, record localrepo.Record, node anchorRemoteNode, svn anchorProjectionLocalClient, revision int64, uuid string) error {
	before, err := inspectAnchorDeleteFileState(ctx, m.helper, record.LocalPath, node.Path)
	if err != nil {
		return err
	}
	if err = anchorProjectionLocalProof(record, node, before); err != nil {
		return client.NewProjectionConflict(revision, []client.ProjectionConflict{{Path: node.Path, Reason: client.ProjectionUnverified}})
	}
	rows, err := svn.Status(ctx, record.LocalPath, []string{node.Path})
	if err != nil {
		return err
	}
	unversioned, tracked := false, false
	for _, row := range rows {
		name := row.Path
		if filepath.IsAbs(name) {
			name, err = filepath.Rel(record.LocalPath, name)
			if err != nil {
				return err
			}
		}
		if filepath.ToSlash(name) != node.Path {
			continue
		}
		if row.Item == "unversioned" {
			unversioned = true
			continue
		}
		clean, local := anchorSVNLocalState(row)
		if !clean || !local {
			return client.NewProjectionConflict(revision, []client.ProjectionConflict{{Path: node.Path, Reason: client.ProjectionUnverified}})
		}
		tracked = true
	}
	if !tracked {
		if !unversioned {
			return errors.New("SVN recovery: retained file status is incomplete")
		}
		if _, err = svn.UpdateAdoptPath(ctx, record.LocalPath, node.Path, revision); err != nil {
			return err
		}
	}
	// Reuse ONLY the private read-only BASE checksum inspection, never the
	// deletion/staging verbs. A pinned HEAD and exact UUID/path bind its SHA1.
	proof, err := svn.LocalFileDeletePreflight(ctx, record.LocalPath, client.RemoteFileDelete{
		RootURL: record.RepoURL, UUID: uuid, BaseRevision: revision, Source: node.Path,
		OperationID: record.OperationID, Message: "Verify retained SVN recovery file",
	})
	if err != nil {
		return err
	}
	if proof.BaseRevision != revision || proof.ChecksumSHA1 == "" {
		return errors.New("SVN recovery: retained file has another BASE")
	}
	return m.verifySVNProjectionLocalBytes(ctx, record, node, before.FileID, proof.ChecksumSHA1)
}

func (m *anchorManager) verifySVNProjectionLocalBytes(ctx context.Context, record localrepo.Record, node anchorRemoteNode, expectedID, checksum string) error {
	wide, err := windows.UTF16PtrFromString(filepath.Join(record.LocalPath, filepath.FromSlash(node.Path)))
	if err != nil {
		return err
	}
	// Attribute-only first, no recall. Exclude writes AND replacement before
	// checking residency, then open bytes while that namespace pin stays held.
	guard, err := windows.CreateFile(wide, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_OPEN_NO_RECALL, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(guard)
	state, err := inspectAnchorDeleteFileState(ctx, m.helper, record.LocalPath, node.Path)
	if err != nil {
		return err
	}
	if state.FileID != expectedID {
		return errors.New("SVN recovery: retained object was replaced")
	}
	if err = anchorProjectionLocalProof(record, node, state); err != nil {
		return err
	}
	data, err := windows.CreateFile(wide, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_OPEN_NO_RECALL, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(data)
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(data, &info); err != nil {
		return err
	}
	if moveObjectID(anchorReleaseID(info)) != expectedID || info.NumberOfLinks != 1 {
		return errors.New("SVN recovery: retained object binding changed")
	}
	if err = verifyAnchorDeleteContents(ctx, data, node.Size, checksum); err != nil {
		if errors.Is(err, errAnchorDeleteBytesDiffer) {
			return client.NewProjectionConflict(0, []client.ProjectionConflict{{Path: node.Path, Reason: client.ProjectionRemoteChanged}})
		}
		return fmt.Errorf("SVN recovery: retained bytes differ from current server BASE; publication held: %w", err)
	}
	return ctx.Err()
}
