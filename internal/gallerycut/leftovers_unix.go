//go:build openbsd || linux

package gallerycut

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"filees/internal/fsdurable"
	"filees/internal/storagewatch"
	"filees/pkg/repoworker"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func lowerHex(s string, n int) bool { return len(s) == n && strings.Trim(s, "0123456789abcdef") == "" }
func validNames(id string, names []string) bool {
	if !lowerHex(id, 64) || len(names) > 2 {
		return false
	}
	token := ""
	seen := map[string]bool{}
	for _, n := range names {
		suffix, ok := strings.CutPrefix(n, id+".part-")
		t := strings.TrimSuffix(suffix, ".mp4")
		if !ok || !lowerHex(t, 16) || seen[n] || (token != "" && t != token) {
			return false
		}
		token = t
		seen[n] = true
	}
	return true
}
func validUUID(s string) bool {
	u, e := uuid.Parse(s)
	return e == nil && u != uuid.Nil && u.String() == s
}
func (b Broker) validBinding() bool {
	return validUUID(b.RealmID) && filepath.IsAbs(b.Gate.Root) && filepath.IsAbs(b.CacheDir) && b.CacheDir != "/" && filepath.Clean(b.CacheDir) == b.CacheDir
}

type directoryID struct{ Device, Inode uint64 }
type cutDebt struct {
	Realm, ID        string
	Directory        directoryID
	Published, Bytes int64    // original report, not a deduction from current free space
	Names            []string // still unaccounted for
}

// Walk trusted session paths component by component without following links.
// A verified directory fd, not a joined filename, anchors all subsequent probes.
func openPlayback(path string) (*os.File, directoryID, error) {
	var zero directoryID
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, e := unix.Open("/", flags, 0)
	if e != nil {
		return nil, zero, e
	}
	for _, name := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		next, err := unix.Openat(fd, name, flags, 0)
		unix.Close(fd)
		if err != nil {
			return nil, zero, err
		}
		fd = next
	}
	var st unix.Stat_t
	if e = unix.Fstat(fd, &st); e != nil {
		unix.Close(fd)
		return nil, zero, e
	}
	return os.NewFile(uintptr(fd), path), directoryID{uint64(st.Dev), uint64(st.Ino)}, nil
}
func (b Broker) debtDir() string { return filepath.Join(b.Gate.Root, "gallery-leftovers-"+b.RealmID) }
func (b Broker) record(lease string, d cutDebt) error {
	dir := b.debtDir()
	if err := storagewatch.EnsurePrivateDirectory(dir, b.Gate.Root); err != nil {
		return err
	}
	if err := fsdurable.SyncDir(b.Gate.Root); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".saving-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	e := json.NewEncoder(f).Encode(d)
	if err = errors.Join(e, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(dir, lease)); err != nil {
		return err
	}
	return fsdurable.SyncDir(dir)
}

// Reconcile only edits FileES receipts. Sweep remains the sole remover of
// playback files. A substituted directory or an existing name is not proof.
func (b Broker) Reconcile(ctx context.Context) error {
	if !b.validBinding() {
		return errors.New("invalid gallery session binding")
	}
	dir := b.debtDir()
	entries, e := os.ReadDir(dir)
	if errors.Is(e, os.ErrNotExist) || e == nil && len(entries) == 0 {
		return nil
	}
	if e != nil {
		return e
	}
	return b.Gate.WithWriter(ctx, func() error {
		return repoworker.TryWithFileLock(filepath.Join(b.Gate.Root, ".gallery-cut.lock"), func() error {
			entries, e := os.ReadDir(dir)
			if e != nil {
				return e
			}
			f, identity, e := openPlayback(b.CacheDir)
			if e != nil {
				return e
			}
			defer f.Close()
			for _, entry := range entries {
				if e := ctx.Err(); e != nil {
					return e
				}
				name := entry.Name()
				if strings.HasPrefix(name, ".saving-") {
					continue
				}
				if !validUUID(name) || !entry.Type().IsRegular() {
					return errors.New("invalid gallery receipt")
				}
				path := filepath.Join(dir, name)
				raw, e := os.ReadFile(path)
				if e != nil {
					return e
				}
				var d cutDebt
				if e = json.Unmarshal(raw, &d); e != nil || d.Realm != b.RealmID || len(d.Names) == 0 || !validNames(d.ID, d.Names) || d.Bytes < 0 || d.Published < 0 {
					return errors.New("invalid gallery leftover receipt")
				}
				if d.Directory != identity {
					continue
				}
				var keep []string
				for _, n := range d.Names {
					var st unix.Stat_t
					e := unix.Fstatat(int(f.Fd()), n, &st, unix.AT_SYMLINK_NOFOLLOW)
					if e == nil {
						keep = append(keep, n)
						continue
					}
					if !errors.Is(e, unix.ENOENT) {
						return fmt.Errorf("check gallery leftover: %w", e)
					}
				}
				if len(keep) == len(d.Names) {
					continue
				}
				current, id, e := openPlayback(b.CacheDir)
				if e != nil {
					return e
				}
				current.Close()
				if id != identity {
					continue
				}
				if len(keep) > 0 {
					d.Names = keep
					if e = b.record(name, d); e != nil {
						return e
					}
					continue
				}
				if e = os.Remove(path); e != nil {
					return e
				}
				if e = fsdurable.SyncDir(dir); e != nil {
					return e
				}
			}
			return nil
		})
	})
}
