package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"filees/internal/storagewatch"
	"filees/public-shares/storage"
)

// withArchiveResidentRootsStopped is an internal inspection barrier, not a
// service manager or an upgrade entry point. The coordinator must stop and reap
// the actual services first, and supply roots from authenticated configuration
// for BOTH the old and candidate installations. A service without an Owner
// (e.g. links with cache disabled) needs a separate service-manager drain proof.
// This gate alone cannot prove that an old binary used Owner or inherited it.
// Caller holds installer exclusion, writer/session drain and a verified binding.
// No automatic service restart or clearing of installation-stop occurs here.
func withArchiveResidentRootsStopped(ctx context.Context, gate storagewatch.Gate, binding storagewatch.InstallationBinding, roots []string, inspect func() error) (result error) {
	if inspect == nil || len(roots) == 0 {
		return errors.New("resident inspection requires an explicit complete root set")
	}
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		stop, err := gate.InstallationStop()
		if err != nil {
			return err
		}
		if stop == nil || stop.InstallationBinding != binding {
			return errors.New("resident inspection requires its existing installation stop")
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	// Validate all paths before acquiring/creating any lock. OpenRoot binds a
	// root handle, but the configured spelling must not traverse symlink parents.
	seen := make(map[string]bool)
	identities := make(map[string]os.FileInfo)
	for _, root := range roots {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == filepath.VolumeName(root)+string(filepath.Separator) || seen[root] {
			return errors.New("resident roots must be distinct canonical dedicated directories")
		}
		seen[root] = true
		if err := archiveStagedRegularDirectory(root); err != nil {
			return err
		}
		info, err := os.Lstat(root)
		if err != nil {
			return err
		}
		identities[root] = info
	}
	owners := make([]*storage.Owner, 0, len(roots))
	defer func() {
		for i := len(owners) - 1; i >= 0; i-- {
			result = errors.Join(result, owners[i].Close())
		}
	}()
	for _, root := range roots {
		if err := check(); err != nil {
			return err
		}
		owner, err := storage.Own(root)
		if err != nil {
			return err // busy is not stopped; never kill or unlink a lock
		}
		owners = append(owners, owner)
	}
	if err := check(); err != nil {
		return err
	}
	checkRoots := func() error {
		for root, previous := range identities {
			if err := archiveStagedRegularDirectory(root); err != nil {
				return err
			}
			current, err := os.Lstat(root)
			if err != nil || !os.SameFile(previous, current) {
				return errors.New("resident root identity changed")
			}
		}
		return nil
	}
	if err := checkRoots(); err != nil {
		return err
	}
	if err := inspect(); err != nil {
		return err
	}
	if err := checkRoots(); err != nil {
		return err
	}
	return check()
}

func archiveStagedRegularDirectory(root string) error {
	for current := root; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("resident root traverses an alias or non-directory")
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}
