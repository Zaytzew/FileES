package commit

import (
	"os"

	"golang.org/x/sys/unix"
)

func installOfflineVersion(live, incoming, saved string) error {
	// The copy name belongs to a new private directory. On success the inode
	// at that name is the displaced file, even for a concurrent open writer.
	if err := os.Link(incoming, saved); err != nil {
		return err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, live, unix.AT_FDCWD, saved, unix.RENAME_EXCHANGE); err != nil {
		_ = os.Remove(saved)
		return err
	}
	return nil
}
