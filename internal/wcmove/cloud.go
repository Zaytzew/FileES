package wcmove

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// CloudFS is supplied only by the Windows Cloud Files adapter. Descriptions
// are immutable portable snapshots, never file IDs or an instruction from IPC.
// Unknown reparse points and incomplete downloads must be refused by Check or
// Describe. The ordinary backend remains the default and never uses this path.
type CloudFS interface {
	Check(string, fs.FileInfo) error
	Describe(context.Context, string, fs.FileInfo) (metadata string, resident int64, err error)
	Copy(context.Context, string, string, string) error
	Finalize(context.Context, string, string) error
	PrepareRoot(context.Context, string) error
	ValidateRoot(context.Context, string) error
	Remove(context.Context, string) error
	RetireRoot(context.Context, string) error
}

func OpenCloud(ctx context.Context, journal, source, target string, cloud CloudFS) (*Move, error) {
	return openContext(ctx, journal, source, target, cloud)
}

func (m *Move) check(p string, st fs.FileInfo) error {
	if m.cloud != nil {
		return m.cloud.Check(p, st)
	}
	return plain(p, st)
}

func (m *Move) plainAncestors(p string) error {
	for {
		st, err := os.Lstat(p)
		if err == nil {
			if err = m.check(p, st); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		next := filepath.Dir(p)
		if next == p {
			return nil
		}
		p = next
	}
}

func (m *Move) inventory(ctx context.Context, root string) ([]entry, error) {
	return inventoryWith(ctx, root, m)
}

func (m *Move) digest(ctx context.Context, path string) (string, error) {
	return digestWith(ctx, path, m)
}

// CopyResidentFile requires an independent proof that all bytes are resident.
// It must never be used for an online-only or partially downloaded object.
func CopyResidentFile(ctx context.Context, source, target string, mode fs.FileMode) error {
	return copyFile(ctx, source, target, mode)
}

func (m *Move) validateCloudRoots(ctx context.Context) error {
	if m.cloud == nil {
		return nil
	}
	for _, p := range []string{m.Source, m.Target, m.Retained} {
		if !exists(p) {
			continue
		}
		if err := m.cloud.ValidateRoot(ctx, p); err != nil {
			// A crash after unregistering the already empty retained root is a
			// cleanup-only boundary, never permission to adopt an ordinary source.
			if p == m.Retained && m.Phase == "cleanup" {
				if err := m.checkEmptyRetained(p); err == nil {
					continue
				}
			}
			return err
		}
	}
	return nil
}

func (m *Move) checkEmptyRetained(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode()&fs.ModeSymlink != 0 {
		return errors.New("invalid empty retained root")
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("retained point is not empty")
	}
	return nil
}
