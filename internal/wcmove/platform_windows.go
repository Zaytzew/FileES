//go:build windows

package wcmove

import (
	"context"
	"errors"
	"golang.org/x/sys/windows"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

func IsCrossDevice(err error) bool { return errors.Is(err, syscall.Errno(17)) } // ERROR_NOT_SAME_DEVICE
func plain(path string, st fs.FileInfo) error {
	p, err := windows.UTF16PtrFromString(longPath(path))
	if err != nil {
		return err
	}
	a, err := windows.GetFileAttributes(p)
	if err != nil {
		return err
	}
	if a&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_OFFLINE) != 0 || !st.IsDir() && !st.Mode().IsRegular() {
		return errors.New("ordinary cross-volume move refuses reparse/offline/special files")
	}
	return nil
}
func longPath(s string) string {
	if strings.HasPrefix(s, `\\?\`) {
		return s
	}
	if strings.HasPrefix(s, `\\`) {
		return `\\?\UNC\` + s[2:]
	}
	return `\\?\` + s
}

var copyFileEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("CopyFileExW")

func availableSpace(path string) (int64, error) {
	p, err := windows.UTF16PtrFromString(longPath(path))
	if err != nil {
		return 0, err
	}
	var n uint64
	if err = windows.GetDiskFreeSpaceEx(p, &n, nil, nil); err != nil {
		return 0, err
	}
	if n > uint64(^uint64(0)>>1) {
		n = uint64(^uint64(0) >> 1)
	}
	return int64(n), nil
}

var copyContexts sync.Map
var copySequence atomic.Uint64
var copyCallback = syscall.NewCallback(func(a, b, c, d, e, f, g, h, id uintptr) uintptr {
	if ctx, ok := copyContexts.Load(id); !ok || ctx.(context.Context).Err() != nil {
		return 1
	}
	return 0
})

func copyFile(ctx context.Context, src, dst string, mode fs.FileMode) error {
	// Native copy retains NTFS streams/attributes/security. Its progress callback
	// permits cancellation without buffering a large film in process memory.
	s, err := windows.UTF16PtrFromString(longPath(src))
	if err != nil {
		return err
	}
	d, err := windows.UTF16PtrFromString(longPath(dst))
	if err != nil {
		return err
	}
	id := uintptr(copySequence.Add(1))
	copyContexts.Store(id, ctx)
	defer copyContexts.Delete(id)
	ok, _, err := copyFileEx.Call(uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(d)), copyCallback, id, 0, 1) // FAIL_IF_EXISTS
	runtime.KeepAlive(s)
	runtime.KeepAlive(d)
	if ok == 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	attributes, err := windows.GetFileAttributes(d)
	if err != nil {
		return err
	}
	if attributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		if err = windows.SetFileAttributes(d, attributes&^windows.FILE_ATTRIBUTE_READONLY); err != nil {
			return err
		}
		defer windows.SetFileAttributes(d, attributes)
	}
	f, err := os.OpenFile(dst, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
