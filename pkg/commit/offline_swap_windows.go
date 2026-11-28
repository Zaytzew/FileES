package commit

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var replaceOfflineFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReplaceFileW")

// Save the actual displaced file, including any write racing the last check.
func installOfflineVersion(live, incoming, saved string) error {
	paths := [3]*uint16{}
	for i, p := range []string{live, incoming, saved} {
		v, err := windows.UTF16PtrFromString(p)
		if err != nil {
			return err
		}
		paths[i] = v
	}
	ok, _, err := replaceOfflineFile.Call(uintptr(unsafe.Pointer(paths[0])), uintptr(unsafe.Pointer(paths[1])), uintptr(unsafe.Pointer(paths[2])), 0, 0, 0)
	if ok == 0 {
		return err
	}
	return nil
}
