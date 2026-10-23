//go:build !windows

package wcmove

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"
)

func IsCrossDevice(err error) bool { return errors.Is(err, syscall.EXDEV) }
func plain(_ string, st fs.FileInfo) error {
	if !st.IsDir() && !st.Mode().IsRegular() {
		return errors.New("ordinary cross-volume move refuses links/special files")
	}
	return nil
}
func copyFile(ctx context.Context, src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode.Perm())
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(out, contextReader{ctx, in}, make([]byte, 256<<10))
	if err == nil {
		err = out.Chmod(mode.Perm())
	}
	if err == nil {
		err = out.Sync()
	}
	if e := out.Close(); err == nil {
		err = e
	}
	return err
}
