//go:build windows && !nocfapi

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"filees/internal/wcmove"
	"filees/pkg/localrepo"
	"golang.org/x/sys/windows"
)

// Kept beside the private mover journal, never in the working copy. The
// original bytes remain a backup even after the lifecycle retires its pointer.
// Target metadata cannot change until the mover has finished byte verification
// and retained cleanup; otherwise Prepare's crash replay would reject it.
type anchorMoveBinding struct {
	Schema, Operation, Server, Repo, URL, Source, Target string
	OldRoot, NewRoot                                     anchorReleaseFileID
	Files                                                []anchorMoveBindingFile
}

type anchorMoveBindingFile struct {
	Name   string
	Before []byte
}

var anchorMoveBindingNames = []string{"anchor-tree.json", "anchor-reprojection.json"}

func anchorMoveBindingPath(r localrepo.Record) string {
	return r.RelocationCopyJournal + ".anchor-binding.json"
}

func anchorBindingDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func anchorBindingRead(path string, limit int64) ([]byte, error) {
	f, info, err := openAnchorReleaseFile(path, false)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.FileSizeHigh != 0 || int64(info.FileSizeLow) > limit {
		return nil, errors.New("binding metadata exceeds limit")
	}
	return io.ReadAll(io.LimitReader(f, limit+1))
}

func anchorBindingDecode(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return errors.New("trailing binding data")
	}
	return nil
}

func anchorBindingTree(raw []byte, r localrepo.Record, root anchorReleaseFileID) (anchorRemoteTree, error) {
	tree := anchorRemoteTree{Revision: -1}
	if err := anchorBindingDecode(raw, &tree); err != nil {
		return tree, err
	}
	if len(raw) > anchorTreeMetadataBytes || tree.Schema != "filees.anchor-tree/v1" || tree.Operation != r.OperationID || tree.URL != r.RepoURL || tree.Root != root || root.Index == 0 || tree.Revision < 0 || (tree.Revision == 0 && len(tree.Nodes) != 0) {
		return tree, errors.New("move tree binding changed")
	}
	return tree, validateAnchorRemoteNodes(tree.Nodes)
}

func anchorBindingInventory(m *wcmove.Move, name string) (string, bool) {
	for _, e := range m.Entries {
		if e.Path == ".filees/"+name {
			return e.Hash, e.Mode.IsRegular() && e.Cloud == "" && len(e.Hash) == 64
		}
	}
	return "", false
}

func anchorBindingRoot(root string) (anchorReleaseFileID, func(), error) {
	guards, err := guardAnchorReleaseDirectories(filepath.Join(root, ".filees"), root)
	if err != nil {
		return anchorReleaseFileID{}, nil, err
	}
	var info windows.ByHandleFileInformation
	// The final handle is .filees, its predecessor is the exact WC root.
	err = windows.GetFileInformationByHandle(guards[len(guards)-2], &info)
	if err != nil {
		closeAnchorReleaseGuards(guards)
		return anchorReleaseFileID{}, nil, err
	}
	return anchorReleaseID(info), func() { closeAnchorReleaseGuards(guards) }, nil
}

func validateAnchorMoveBinding(r localrepo.Record, m *wcmove.Move, p anchorMoveBinding) error {
	if !r.Anchor || p.Schema != "filees.anchor-move-binding/v1" || p.Operation != r.OperationID || p.Server != r.ServerID || p.Repo != r.RepoID || p.URL != r.RepoURL || p.Source != m.Source || p.Target != m.Target || p.OldRoot.Index == 0 || p.NewRoot.Index == 0 || p.OldRoot == p.NewRoot || len(p.Files) > len(anchorMoveBindingNames) {
		return errors.New("move binding receipt differs from lifecycle")
	}
	seen := map[string]bool{}
	for _, f := range p.Files {
		if f.Name != anchorMoveBindingNames[0] && f.Name != anchorMoveBindingNames[1] || seen[f.Name] {
			return errors.New("invalid binding receipt entry")
		}
		seen[f.Name] = true
		hash, ok := anchorBindingInventory(m, f.Name)
		if !ok || !strings.EqualFold(hash, anchorBindingDigest(f.Before)) {
			return errors.New("binding backup differs from verified copy")
		}
		if _, err := anchorBindingTree(f.Before, r, p.OldRoot); err != nil {
			return err
		}
	}
	for _, name := range anchorMoveBindingNames {
		_, present := anchorBindingInventory(m, name)
		if present != seen[name] {
			return errors.New("incomplete binding backup")
		}
	}
	return nil
}

func readAnchorMoveBinding(r localrepo.Record, m *wcmove.Move) (anchorMoveBinding, error) {
	var p anchorMoveBinding
	raw, err := anchorBindingRead(anchorMoveBindingPath(r), 360<<20)
	if err == nil {
		err = anchorBindingDecode(raw, &p)
	}
	if err == nil {
		err = validateAnchorMoveBinding(r, m, p)
	}
	return p, err
}

func writeAnchorMoveBinding(r localrepo.Record, p anchorMoveBinding) error {
	path := anchorMoveBindingPath(r)
	guards, err := guardAnchorReleaseDirectories(filepath.Dir(path), "")
	if err != nil {
		return err
	}
	defer closeAnchorReleaseGuards(guards)
	raw, err := json.Marshal(p)
	if err != nil || len(raw) > 360<<20 {
		return errors.New("binding receipt encoding failed or too large")
	}
	// Publish a complete flushed receipt without replacing an existing
	// authority. A crash before the rename leaves only an unused temp file.
	f, err := os.CreateTemp(filepath.Dir(path), ".anchor-binding-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	from, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
}

func prepareAnchorRelocationBinding(r localrepo.Record, m *wcmove.Move) error {
	if _, err := readAnchorMoveBinding(r, m); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if m.Phase != "ready" {
		return errors.New("completed move without root binding proof requires explicit repair")
	}
	oldRoot, oldDone, err := anchorBindingRoot(m.Retained)
	if err != nil {
		return err
	}
	defer oldDone()
	newRoot, newDone, err := anchorBindingRoot(m.Target)
	if err != nil {
		return err
	}
	defer newDone()
	return captureAnchorMoveBinding(r, m, oldRoot, newRoot)
}

func captureAnchorMoveBinding(r localrepo.Record, m *wcmove.Move, oldRoot, newRoot anchorReleaseFileID) error {
	p := anchorMoveBinding{Schema: "filees.anchor-move-binding/v1", Operation: r.OperationID, Server: r.ServerID, Repo: r.RepoID, URL: r.RepoURL, Source: m.Source, Target: m.Target, OldRoot: oldRoot, NewRoot: newRoot}
	for _, name := range anchorMoveBindingNames {
		raw, err := anchorBindingRead(filepath.Join(m.Target, ".filees", name), anchorTreeMetadataBytes)
		_, present := anchorBindingInventory(m, name)
		if os.IsNotExist(err) && !present {
			continue
		}
		if err != nil {
			return err
		}
		p.Files = append(p.Files, anchorMoveBindingFile{Name: name, Before: raw})
	}
	if err := validateAnchorMoveBinding(r, m, p); err != nil {
		return err
	}
	return writeAnchorMoveBinding(r, p)
}

func finishAnchorRelocationBinding(r localrepo.Record, m *wcmove.Move) error {
	if m.Phase != "done" || r.LocalPath != m.Target {
		return errors.New("root rebind requires completed move at active target")
	}
	p, err := readAnchorMoveBinding(r, m)
	if err != nil {
		return err
	}
	root, done, err := anchorBindingRoot(m.Target)
	if err != nil {
		return err
	}
	defer done()
	if root != p.NewRoot {
		return errors.New("move target root replaced after binding proof")
	}
	// Preflight every file before the first effect. Replay accepts only the
	// exact before-image or our deterministic after-image, never another tree.
	for _, f := range p.Files {
		if _, err := anchorBindingCurrent(r, p, f); err != nil {
			return err
		}
	}
	for _, f := range p.Files {
		tree, err := anchorBindingCurrent(r, p, f)
		if err != nil {
			return err
		}
		if err := saveAnchorRemoteTreeAt(r, tree, filepath.Join(m.Target, ".filees", f.Name)); err != nil {
			return err
		}
	}
	return nil
}

func anchorBindingCurrent(r localrepo.Record, p anchorMoveBinding, f anchorMoveBindingFile) (anchorRemoteTree, error) {
	tree, err := anchorBindingTree(f.Before, r, p.OldRoot)
	if err != nil {
		return tree, err
	}
	tree.Root = p.NewRoot
	after, err := json.Marshal(tree)
	if err != nil {
		return tree, err
	}
	current, err := anchorBindingRead(filepath.Join(p.Target, ".filees", f.Name), anchorTreeMetadataBytes)
	if err == nil && !bytes.Equal(current, f.Before) && !bytes.Equal(current, after) {
		err = fmt.Errorf("%s changed since verified move", f.Name)
	}
	return tree, err
}
