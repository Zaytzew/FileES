//go:build windows && !nocfapi

package main

// Explicit preview/confirm resolution. A local file is NEVER overwritten or
// republished: retain an independent durable copy, verify it, revert only its
// exact resident CFAPI object, then move the original to an ordinary sibling
// recovery folder. SVN alone subsequently drains its queue and receives HEAD.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"filees/pkg/commit"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

const recoveryPreserveLimit = 256

func (anchorBatchAdapter) RecoveryPreservationSupported() {}

type projectionObstruction struct {
	Root             anchorReleaseFileID
	Path, FileID     string
	LocalPlaceholder bool
}

type anchorRecoveryFile struct {
	SHA256      string `json:",omitempty"` // ordinary file content presented for consent
	Node        anchorRemoteNode
	FileID, USN string
}

func (f anchorRecoveryFile) matchesOrdinary(st cfapiAnswer) bool {
	return st.OK && !st.Placeholder && !st.Directory && !st.Local && !st.Partial && st.Identity == "" && st.Size != nil && *st.Size == f.Node.Size && st.FileID == f.FileID && st.USN == f.USN && st.USN != "" && st.USN != "0"
}

// Bind the preview to the native file-remove and the current file generation.
func (m *anchorManager) obstructingRecoveryFile(ctx context.Context, r localrepo.Record, w projectionObstruction) (anchorRecoveryFile, error) {
	var f anchorRecoveryFile
	path := filepath.Join(r.LocalPath, filepath.FromSlash(w.Path))
	parents, err := guardAnchorReleaseDirectories(filepath.Dir(path), r.LocalPath)
	if err != nil {
		return f, err
	}
	defer closeAnchorReleaseGuards(parents)
	if w.LocalPlaceholder {
		st, err := inspectAnchorDeleteFileState(ctx, m.helper, r.LocalPath, w.Path)
		if err != nil {
			return f, err
		}
		if !anchorProjectionLocalState(st) || st.FileID != w.FileID {
			return f, ipcserver.ErrAnchorSelectionChanged
		}
		f.FileID, f.USN = st.FileID, st.USN
		f.Node.Path, f.Node.Kind, f.Node.Size = w.Path, "file", *st.Size
		return f, nil
	}
	src, info, err := openAnchorReleaseFile(path, false)
	if err != nil {
		return f, err
	}
	defer src.Close()
	st, err := inspectAnchorDeleteFileState(ctx, m.helper, r.LocalPath, w.Path)
	if err != nil {
		return f, err
	}
	f.FileID = w.FileID
	f.USN = st.USN
	f.Node.Path = w.Path
	f.Node.Kind = "file"
	f.Node.Size = int64(uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow))
	if moveObjectID(anchorReleaseID(info)) != w.FileID || !f.matchesOrdinary(st.cfapiAnswer) {
		return f, ipcserver.ErrAnchorSelectionChanged
	}
	f.SHA256, err = hashAnchorRelease(ctx, src, nil, f.Node.Size)
	return f, err
}

type anchorRecoverySelection struct {
	Operation, Server, Repo, URL, WC, UUID string
	Root                                   anchorReleaseFileID
	Revision                               int64
	Files                                  []anchorRecoveryFile
	Pending                                *anchorRecoveryPreservation
	Obstruction                            *projectionObstruction `json:",omitempty"`
}
type anchorRecoveryPreservation struct {
	Schema, Operation, Fingerprint string
	Root                           anchorReleaseFileID
	Records                        []anchorReleaseRecord
}

func recoveryPreservePath(wc string) string {
	return filepath.Join(wc, ".filees", "state", commit.RecoveryPreservePendingName)
}

func recoveryPreserveDestination(r anchorReleaseRecord) string {
	return filepath.Join(filepath.Dir(r.Identity.WC), "FileES-odzyskane", r.ID, filepath.Base(filepath.FromSlash(r.Identity.Rel)))
}

// Called under the shared lifecycle intent, both at preview and before moving data.
func (m *anchorManager) checkRecoveryArchive(wc string) error {
	parent := filepath.Dir(wc)
	archive := filepath.Join(parent, "FileES-odzyskane")
	if parent == wc {
		return errors.New("preservation requires a sibling outside the project folder")
	}
	for _, record := range m.lifecycle.List() {
		if shellPathProtected(archive, []string{record.LocalPath, record.PendingLocalPath, record.PreservedAlternatePath}) {
			return errors.New("preservation destination overlaps a project folder")
		}
	}
	return nil
}

func readRecoveryPreservation(ctx context.Context, record localrepo.Record, root anchorReleaseFileID) (*anchorRecoveryPreservation, error) {
	f, info, err := openAnchorReleaseFile(recoveryPreservePath(record.LocalPath), false)
	if os.IsNotExist(err) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.FileSizeHigh != 0 || info.FileSizeLow > 1<<20 {
		return nil, errors.New("preservation intent exceeds limit")
	}
	var p anchorRecoveryPreservation
	d := json.NewDecoder(anchorReleaseReader{ctx, io.LimitReader(f, (1<<20)+1)})
	d.DisallowUnknownFields()
	if err = d.Decode(&p); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF || p.Schema != "filees.recovery-preserve/v1" || p.Operation != record.OperationID || p.Root != root ||
		len(p.Records) == 0 || len(p.Records) > recoveryPreserveLimit || len(p.Fingerprint) != 64 {
		return nil, errors.New("preservation intent differs from current point")
	}
	seen := map[string]bool{}
	for _, r := range p.Records {
		i := r.Identity
		if validateAnchorReleaseIdentity(i) != nil || i.WC != record.LocalPath || i.RepoURL != record.RepoURL || i.ServerID != record.ServerID || i.RepoID != record.RepoID ||
			r.Root != root || r.Version != 2 || r.Phase != "retained" || r.Source.Index == 0 || seen[i.Rel] {
			return nil, errors.New("preservation file binding differs")
		}
		if id, err := uuid.Parse(r.ID); err != nil || id.String() != r.ID {
			return nil, errors.New("invalid preservation ID")
		}
		seen[i.Rel] = true
	}
	return &p, ctx.Err()
}

func recoverySelectionPreview(s anchorRecoverySelection) (contract.RepoAnchorPlan, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return contract.RepoAnchorPlan{}, err
	}
	h := sha256.Sum256(raw)
	p := contract.RepoAnchorPlan{Directory: true, Fingerprint: hex.EncodeToString(h[:])}
	if s.Pending != nil {
		p.Fingerprint = s.Pending.Fingerprint
		for _, r := range s.Pending.Records {
			p.Files++
			p.PreservePaths = append(p.PreservePaths, r.Identity.Rel)
			p.Bytes += r.Size
		}
	} else {
		for _, f := range s.Files {
			p.Files++
			p.PreservePaths = append(p.PreservePaths, f.Node.Path)
			p.Bytes += f.Node.Size
		}
	}
	return p, nil
}

// Pinned network reads happen BEFORE intent/writer admission. There is no
// remote write. A later HEAD is received by the ordinary poller after recovery.
func (a anchorBatchAdapter) recoverySelection(ctx context.Context, p contract.RepoAnchorPlanPayload) (localrepo.Record, anchorRecoverySelection, error) {
	var s anchorRecoverySelection
	r, err := a.record(p)
	if err != nil {
		return r, s, err
	}
	m := a.manager
	if err = m.anchorFetchAuthority(r); err != nil {
		return r, s, err
	}
	if m.repos(r.ServerID, r.RepoID).Summary().Access != "rw" || !commit.HasPendingWorkingCopyRecovery(r.LocalPath) {
		return r, s, ipcserver.ErrAnchorRecoveryRequired
	}
	svn, err := m.svn(r.ServerID)
	if err != nil {
		return r, s, err
	}
	reader, ok := svn.(anchorProjectionLocalClient)
	if !ok {
		return r, s, errors.ErrUnsupported
	}
	s.Revision, err = reader.Revision(ctx, r.RepoURL)
	if err != nil {
		return r, s, err
	}
	s.UUID, err = reader.HistoryRepositoryUUID(ctx, r.RepoURL)
	if err != nil {
		return r, s, err
	}
	if err = m.anchorFetchAuthority(r); err != nil {
		return r, s, err
	}
	m.repos(r.ServerID, r.RepoID).SetObservedHeadRevision(s.Revision)
	m.repos(r.ServerID, r.RepoID).SetHeadRev(s.Revision)
	nodes, err := m.readRemoteTree(ctx, r, s.Revision, false)
	if err != nil {
		return r, s, err
	}
	wanted := map[string]anchorRemoteNode{}
	for _, n := range nodes {
		wanted[n.Path] = n
	}
	leave, err := m.enterMoveIntent(ctx)
	if err != nil {
		return r, s, err
	}
	defer leave()
	err = m.repos(r.ServerID, r.RepoID).WithRecoveryResolution(ctx, func() error {
		if err := m.currentReleaseRecord(r); err != nil {
			return err
		}
		guards, root, err := guardAnchorMoveState(r)
		if err != nil {
			return err
		}
		defer closeAnchorReleaseGuards(guards)
		if err := m.checkRecoveryArchive(r.LocalPath); err != nil {
			return err
		}
		s.Root = root
		s.Operation, s.Server, s.Repo, s.URL, s.WC = r.OperationID, r.ServerID, r.RepoID, r.RepoURL, r.LocalPath
		s.Pending, err = readRecoveryPreservation(ctx, r, root)
		if s.Pending != nil {
			for _, saved := range s.Pending.Records {
				if saved.Identity.RepoUUID != s.UUID {
					return errors.New("preservation repository UUID changed")
				}
			}
		}
		if err != nil || s.Pending != nil {
			return err
		}
		if value, ok := m.obstructedWork.Load(r.OperationID); ok {
			work := value.(projectionObstruction)
			if work.Root != root {
				return ipcserver.ErrAnchorSelectionChanged
			}
			file, err := m.obstructingRecoveryFile(ctx, r, work)
			if err != nil {
				return err
			}
			s.Obstruction, s.Files = &work, []anchorRecoveryFile{file}
			return ctx.Err()
		}
		tree, err := loadAnchorRemoteTree(r, root)
		if err != nil {
			return err
		}
		if s.Revision < tree.Revision {
			return errors.New("server revision regressed")
		}
		hints, err := loadAnchorRemoteTreeAt(r, root, anchorReprojectionPath(r.LocalPath))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		candidates := map[string]anchorRemoteNode{}
		for _, n := range tree.Nodes {
			target, exists := wanted[n.Path]
			if n.Kind == "file" && anchorProjectionDifference(n, target, exists) != "" {
				candidates[n.Path] = n
			}
		}
		for _, n := range hints.Nodes {
			if n.Kind == "file" {
				candidates[n.Path] = n
			}
		}
		var paths []string
		for path := range candidates {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		for _, path := range paths {
			if _, err := os.Lstat(filepath.Join(r.LocalPath, filepath.FromSlash(path))); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return err
			}
			state, err := inspectAnchorDeleteFileState(ctx, m.helper, r.LocalPath, path)
			if err != nil {
				return err
			}
			if !state.Local {
				continue
			}
			if !anchorProjectionLocalState(state) {
				return errors.New("retained file is open, partial or awaiting local verification")
			}
			n := candidates[path]
			n.Size = *state.Size
			s.Files = append(s.Files, anchorRecoveryFile{Node: n, FileID: state.FileID, USN: state.USN})
			if len(s.Files) > recoveryPreserveLimit {
				return errors.New("too many retained files for one preservation")
			}
		}
		return ctx.Err()
	})
	return r, s, err
}

func (a anchorBatchAdapter) recoveryPreservePlan(ctx context.Context, p contract.RepoAnchorPlanPayload) (contract.RepoAnchorPlan, error) {
	_, s, err := a.recoverySelection(ctx, p)
	if err != nil {
		return contract.RepoAnchorPlan{}, err
	}
	return recoverySelectionPreview(s)
}

func (a anchorBatchAdapter) recoveryPreserveExecute(ctx context.Context, p contract.RepoAnchorBatchPayload) (contract.RepoAnchorBatchResult, error) {
	var result contract.RepoAnchorBatchResult
	r, s, err := a.recoverySelection(ctx, p.RepoAnchorPlanPayload)
	if err != nil {
		return result, err
	}
	preview, err := recoverySelectionPreview(s)
	if err != nil {
		return result, err
	}
	if preview.Fingerprint != p.Fingerprint || preview.Files == 0 {
		return result, ipcserver.ErrAnchorSelectionChanged
	}
	m := a.manager
	store, err := m.releaseStore()
	if err != nil {
		return result, err
	}
	leave, err := m.enterMoveIntent(ctx)
	if err != nil {
		return result, err
	}
	defer leave()
	result = contract.RepoAnchorBatchResult{LocalPath: r.LocalPath, Path: ".", State: "partial", Total: preview.Files}
	var selectedPaths []string
	if s.Pending != nil {
		for _, saved := range s.Pending.Records {
			selectedPaths = append(selectedPaths, saved.Identity.Rel)
		}
	} else {
		for _, f := range s.Files {
			selectedPaths = append(selectedPaths, f.Node.Path)
		}
	}
	err = m.repos(r.ServerID, r.RepoID).WithRecoveryResolution(ctx, func() error {
		if err := m.anchorFetchAuthority(r); err != nil {
			return err
		}
		guards, root, err := guardAnchorMoveState(r)
		if err != nil {
			return err
		}
		defer closeAnchorReleaseGuards(guards)
		if root != s.Root {
			return ipcserver.ErrAnchorSelectionChanged
		}
		if err := m.checkRecoveryArchive(r.LocalPath); err != nil {
			return err
		}
		m.mu.Lock()
		connection := m.running[anchorKey(r)]
		m.mu.Unlock()
		if connection.bridge == nil || connection.providerCtx == nil || connection.providerCtx.Err() != nil {
			return ipcserver.ErrDepthUnavailable
		}
		pending := s.Pending
		current, err := readRecoveryPreservation(ctx, r, root)
		if err != nil {
			return err
		}
		expectedRaw, _ := json.Marshal(pending)
		currentRaw, _ := json.Marshal(current)
		if string(expectedRaw) != string(currentRaw) {
			return ipcserver.ErrAnchorSelectionChanged
		}
		if pending == nil {
			if s.Obstruction != nil {
				work, ok := m.obstructedWork.Load(r.OperationID)
				if !ok || work.(projectionObstruction) != *s.Obstruction {
					return ipcserver.ErrAnchorSelectionChanged
				}
			}
			pending = &anchorRecoveryPreservation{Schema: "filees.recovery-preserve/v1", Operation: r.OperationID, Root: root, Fingerprint: p.Fingerprint}
			// Revalidate ALL selected objects before creating any intent/effect.
			for _, f := range s.Files {
				if f.SHA256 != "" {
					continue // prepareAnchorPreservation verifies ID, USN and the approved digest under a read guard.
				}
				st, err := inspectAnchorDeleteFileState(ctx, m.helper, r.LocalPath, f.Node.Path)
				if err != nil {
					return err
				}
				if !anchorProjectionLocalState(st) || st.FileID != f.FileID || st.USN != f.USN || *st.Size != f.Node.Size {
					return ipcserver.ErrAnchorSelectionChanged
				}
			}
			for _, f := range s.Files {
				identity := anchorReleaseIdentity{ServerID: r.ServerID, RepoID: r.RepoID, RepoURL: r.RepoURL, RepoUUID: s.UUID, WC: r.LocalPath, Rel: f.Node.Path, Revision: s.Revision}
				var ordinary *anchorRecoveryFile
				if f.SHA256 != "" {
					ordinary = &f
				}
				j, err := prepareAnchorPreservation(ctx, store, identity, func(c context.Context) (cfapiAnswer, error) {
					st, err := inspectAnchorDeleteFileState(c, m.helper, r.LocalPath, f.Node.Path)
					return st.cfapiAnswer, err
				}, ordinary)
				if err != nil {
					return err
				}
				retained, err := j.inspect(ctx)
				if err != nil {
					return err
				}
				if moveObjectID(retained.Source) != f.FileID || retained.USN != f.USN || retained.Size != f.Node.Size {
					return ipcserver.ErrAnchorSelectionChanged
				}
				pending.Records = append(pending.Records, retained)
			}
			// Every independent byte copy is synced before the immutable request.
			if err := writeAnchorReleaseJSONFileLimit(filepath.Dir(recoveryPreservePath(r.LocalPath)), filepath.Base(recoveryPreservePath(r.LocalPath)), pending, 1<<20); err != nil {
				return err
			}
		}
		for _, retained := range pending.Records {
			if err := m.preserveRecoveryOriginal(ctx, r, store, connection.bridge, retained); err != nil {
				return err
			}
			result.Completed++
		}
		// Keep a permanent receipt in each private backup. Only this intent is
		// retired; the working-copy recovery fence and SVN queue remain intact.
		for _, retained := range pending.Records {
			name := filepath.Join(store, retained.ID, "recovery-preserved.json")
			if _, err := os.Lstat(name); os.IsNotExist(err) {
				if err = writeAnchorReleaseJSONFile(filepath.Dir(name), filepath.Base(name), retained); err != nil {
					return err
				}
			} else if err != nil {
				return err
			} else if saved, err := readAnchorReleaseRecord(ctx, name); err != nil || saved != retained {
				return errors.Join(err, errors.New("preservation receipt differs"))
			}
		}
		return ctx.Err()
	}, selectedPaths...)
	if err == nil {
		// The scanner ACK must be durable BEFORE clearing the preservation
		// request. Failed ACK/second admission leaves a replayable exact intent.
		err = m.repos(r.ServerID, r.RepoID).WithRecoveryResolution(ctx, func() error {
			if err := m.currentReleaseRecord(r); err != nil {
				return err
			}
			guards, root, err := guardAnchorMoveState(r)
			if err != nil {
				return err
			}
			defer closeAnchorReleaseGuards(guards)
			if root != s.Root {
				return ipcserver.ErrAnchorSelectionChanged
			}
			pending, err := readRecoveryPreservation(ctx, r, root)
			if err != nil {
				return err
			}
			if pending == nil || pending.Fingerprint != p.Fingerprint {
				return ipcserver.ErrAnchorSelectionChanged
			}
			if err := retireRecoveryPreservation(ctx, r, pending); err != nil {
				return err
			}
			m.obstructedWork.Delete(r.OperationID)
			return nil
		})
	}
	if err == nil {
		result.State = "attached"
	}
	return result, err
}

// Caller owns intent + WC writer + root guard. The archive is ordinary, on
// the source volume, outside the sync root. Original data is MOVED, not deleted.
func (m *anchorManager) preserveRecoveryOriginal(ctx context.Context, r localrepo.Record, store string, bridge *anchorBridge, record anchorReleaseRecord) error {
	j := &anchorReleaseJournal{store: store, id: record.ID, identity: record.Identity}
	verified, err := j.inspect(ctx)
	if err != nil {
		return err
	}
	if verified != record {
		return errors.New("preservation backup differs")
	}
	target := recoveryPreserveDestination(record)
	for _, dir := range []string{filepath.Dir(filepath.Dir(target)), filepath.Dir(target)} {
		parentGuards, err := guardAnchorReleaseDirectories(filepath.Dir(dir), "")
		if err != nil {
			return err
		}
		defer closeAnchorReleaseGuards(parentGuards)
		if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
			return err
		}
	}
	archiveGuards, err := guardAnchorReleaseDirectories(filepath.Dir(target), "")
	if err != nil {
		return err
	}
	defer closeAnchorReleaseGuards(archiveGuards)
	source := filepath.Join(r.LocalPath, filepath.FromSlash(record.Identity.Rel))
	parents, err := guardAnchorReleaseDirectories(filepath.Dir(source), r.LocalPath)
	if err != nil {
		return err
	}
	defer closeAnchorReleaseGuards(parents)
	if _, err := os.Lstat(source); os.IsNotExist(err) {
		return verifyRecoveryArchived(ctx, target, record)
	} else if err != nil {
		return err
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		return errors.Join(err, errors.New("preservation destination is occupied; original retained"))
	}
	st, err := inspectAnchorDeleteFileState(ctx, m.helper, r.LocalPath, record.Identity.Rel)
	if err != nil {
		return err
	}
	if record.Ordinary && (st.Placeholder || st.FileID != moveObjectID(record.Source) || st.USN != record.USN) {
		return ipcserver.ErrAnchorSelectionChanged
	}
	if st.Placeholder {
		if err := bridge.prepareRelease(ctx, record.Identity.Rel, record.USN, moveObjectID(record.Source), record.Size, record.SHA256); err != nil {
			return err
		}
	}
	wide, err := windows.UTF16PtrFromString(anchorReleaseNativePath(source))
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(wide, windows.GENERIC_READ|windows.DELETE, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_OPEN_NO_RECALL, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), source)
	defer f.Close()
	if err := verifyRecoveryOriginal(ctx, f, record); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := conversionRename(f, target); err != nil {
		return err
	}
	return verifyRecoveryOriginal(ctx, f, record)
}

func verifyRecoveryArchived(ctx context.Context, path string, r anchorReleaseRecord) error {
	f, _, err := openAnchorReleaseFile(path, false)
	if err != nil {
		return err
	}
	defer f.Close()
	return verifyRecoveryOriginal(ctx, f, r)
}

func verifyRecoveryOriginal(ctx context.Context, f *os.File, r anchorReleaseRecord) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return err
	}
	if anchorReleaseID(info) != r.Source || info.NumberOfLinks != 1 || info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_OFFLINE|0x40000|0x400000) != 0 {
		return errors.New("preserved original was replaced or is not fully local")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	digest, err := hashAnchorRelease(ctx, f, nil, r.Size)
	if err != nil {
		return err
	}
	if !strings.EqualFold(digest, r.SHA256) {
		return fmt.Errorf("preserved original bytes changed; retain both copies")
	}
	return ctx.Err()
}

// Retire only the exact ordinary request whose contents were confirmed under
// the writer. A replaced/corrupt request never authorizes clearing a fence.
func retireRecoveryPreservation(ctx context.Context, r localrepo.Record, expected *anchorRecoveryPreservation) error {
	path := recoveryPreservePath(r.LocalPath)
	wide, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(wide, windows.GENERIC_READ|windows.DELETE, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.NumberOfLinks != 1 || info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_OFFLINE|0x40000|0x400000) != 0 || info.FileSizeHigh != 0 || info.FileSizeLow > 1<<20 {
		return errors.New("preservation request is not an ordinary bounded file")
	}
	var got anchorRecoveryPreservation
	d := json.NewDecoder(anchorReleaseReader{ctx, io.LimitReader(f, (1<<20)+1)})
	d.DisallowUnknownFields()
	if err = d.Decode(&got); err != nil {
		return err
	}
	a, _ := json.Marshal(expected)
	b, _ := json.Marshal(got)
	if d.Decode(new(any)) != io.EOF || string(a) != string(b) {
		return errors.New("preservation request changed before retirement")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	remove := byte(1)
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &remove, 1)
}
