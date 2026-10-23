//go:build linux

package wcmove

import "golang.org/x/sys/unix"

func availableSpace(path string) (int64, error) {
	var s unix.Statfs_t
	if err := unix.Statfs(path, &s); err != nil {
		return 0, err
	}
	n := uint64(s.Bavail)
	size := uint64(s.Bsize)
	max := uint64(^uint64(0) >> 1)
	if size != 0 && n > max/size {
		return int64(max), nil
	}
	return int64(n * size), nil
}

func renameNoReplace(source, target string) error {
	return unix.Renameat2(unix.AT_FDCWD, source, unix.AT_FDCWD, target, unix.RENAME_NOREPLACE)
}
