package updater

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
	"strings"

	"filees/internal/serverinstall/manifest"
	"filees/internal/serverinstall/state"
)

// verifyArchivePreimages is an internal, read-only gate for the future
// coordinated upgrade. Both manifests must already have authenticated provenance;
// matching hashes do not prove signatures, freshness, session or resident drain.
// Re-run under exclusion before restore: a historic success is not a capability.
// This does not relax archiveInstallAdmission or enable a public upgrade path.
func (r *Runner) verifyArchivePreimages(ctx context.Context, previous, candidate *manifest.Manifest, entry state.HistoryEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, m := range []*manifest.Manifest{previous, candidate} {
		if m == nil || m.ArchiveFormats == nil {
			return errors.New("archive pre-images require two compatible complete manifests")
		}
		// Apply the normal strict manifest checks too, not only format assertions.
		raw, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if _, err := manifest.Parse(raw); err != nil {
			return err
		}
		if err := m.ValidateArchiveFormats(); err != nil {
			return err
		}
		if m.Platform != r.Config.Platform {
			return errors.New("archive pre-image platform differs from installer")
		}
	}
	if entry.PreviousRelease != previous.ReleaseID || entry.ReleaseID != candidate.ReleaseID || entry.InstalledAt == "" {
		return errors.New("archive pre-image release binding differs")
	}
	if !filepath.IsAbs(entry.BackupDir) || filepath.Clean(entry.BackupDir) != entry.BackupDir {
		return errors.New("archive pre-images require a canonical private backup directory")
	}
	rel, err := filepath.Rel(r.Config.BackupDir, entry.BackupDir)
	if err != nil || !filepath.IsAbs(r.Config.BackupDir) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("archive pre-images escape configured backup storage")
	}
	rootInfo, err := os.Lstat(entry.BackupDir)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 || rootInfo.Mode().Perm()&0077 != 0 {
		return errors.New("archive pre-image root is not a private real directory")
	}
	allowed := make(map[string]bool)
	requiredTargets := make(map[string]bool)
	old := make(map[string]manifest.File)
	for index, m := range []*manifest.Manifest{previous, candidate} {
		seen := make(map[string]bool)
		for _, f := range m.Files {
			target := manifest.ResolveTarget(r.dirs(), f.Target)
			if !filepath.IsAbs(target) || filepath.Clean(target) != target || seen[target] {
				return errors.New("archive pre-image manifest has aliased targets")
			}
			seen[target], allowed[target] = true, true
			requiredTargets[target] = true
			if index == 0 {
				old[target] = f
			}
		}
	}
	// Removed legacy files may also have a pre-image, but only if explicitly
	// named in the authenticated candidate. Config migrations need their own
	// bound receipt; unknown extra journal targets are not silently accepted.
	for _, orphan := range candidate.Orphans {
		allowed[manifest.ResolveOrphanTarget(r.dirs(), orphan)] = true
	}
	seen := make(map[string]bool)
	for _, bf := range entry.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !allowed[bf.Target] || seen[bf.Target] || filepath.Clean(bf.Target) != bf.Target {
			return errors.New("archive pre-image has an unexpected or duplicate target")
		}
		seen[bf.Target] = true
		mf, required := old[bf.Target]
		if !bf.Existed {
			if required || bf.BackupPath != "" || bf.SHA256Before != "" || bf.ModeBefore != "" || bf.UIDBefore != nil || bf.GIDBefore != nil {
				return errors.New("archive pre-image absence is inconsistent")
			}
			continue
		}
		if bf.UIDBefore == nil || bf.GIDBefore == nil || *bf.UIDBefore < 0 || *bf.GIDBefore < 0 {
			return errors.New("archive pre-image ownership is missing or invalid")
		}
		mode, err := recordedBackupMode(bf)
		if err != nil {
			return err
		}
		if required {
			wantMode, err := parseMode(mf.Mode, mf.Kind)
			if err != nil || mode != wantMode || !strings.EqualFold(bf.SHA256Before, mf.SHA256) {
				return fmt.Errorf("archive pre-image differs from previous manifest: %s", bf.Target)
			}
			owner, err := r.ownershipManager().Resolve(mf.Owner, mf.Group)
			if err != nil || *bf.UIDBefore != owner.UID || *bf.GIDBefore != owner.GID {
				return fmt.Errorf("archive pre-image owner differs: %s", bf.Target)
			}
		}
		if bf.BackupPath != filepath.Join(entry.BackupDir, cleanBackupRel(bf.Target)) {
			return errors.New("archive pre-image backup path binding differs")
		}
		if err := archiveStagedRegular(r.Config.BackupDir, bf.BackupPath); err != nil {
			return err
		}
		if err := verifyArchiveBackupBytes(ctx, bf.BackupPath, bf.SHA256Before, mode); err != nil {
			return err
		}
	}
	// Every component of either payload must be represented. Only orphan
	// paths absent from both payloads may be absent from the journal.
	for target := range requiredTargets {
		if !seen[target] {
			return fmt.Errorf("archive pre-image lacks payload component: %s", target)
		}
	}
	return ctx.Err()
}

func verifyArchiveBackupBytes(ctx context.Context, path, expected string, mode os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	mask := os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) || opened.Mode()&mask != mode {
		return errors.New("archive backup identity or mode changed")
	}
	h := sha256.New()
	buffer := make([]byte, 128<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := f.Read(buffer)
		if n > 0 {
			_, _ = h.Write(buffer[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), expected) {
		return errors.New("archive backup sha256 differs")
	}
	return ctx.Err()
}
