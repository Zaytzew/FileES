//go:build linux || openbsd

package storagewatch

import (
	"os"
	"syscall"
)

func writerIdentitySafe(file, parent os.FileInfo) bool {
	f, ok := file.Sys().(*syscall.Stat_t)
	p, parentOK := parent.Sys().(*syscall.Stat_t)
	return ok && parentOK && f.Nlink == 1 && f.Uid == p.Uid && f.Gid == p.Gid
}
