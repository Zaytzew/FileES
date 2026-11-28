package gallerylayout

import (
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
)

// A read-only mode alone is insufficient: an owner can chmod a file
// or replace entries in an ancestor. Check after dropping the writer uid.
func ReaderAccess(view, realm string) error {
	if os.Getuid() == 0 || os.Getuid() != os.Geteuid() {
		return errors.New("invalid Gallery reader identity")
	}
	if !canonical(view) || filepath.Base(view) != "gallery-view" || !canonicalRealm(realm) {
		return errors.New("invalid Gallery reader path")
	}
	dir := filepath.Join(view, realm)
	if e := Local(dir); e != nil {
		return e
	}
	for p := dir; ; p = filepath.Dir(p) {
		if e := readOnly(p, true); e != nil {
			return e
		}
		if p == "/" {
			break
		}
	}
	if e := unix.Access(dir, unix.R_OK|unix.X_OK); e != nil {
		return e
	}
	for _, name := range []string{"view.json", "policy.fence"} {
		file := filepath.Join(dir, name)
		e := readOnly(file, false)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		if e = unix.Access(file, unix.R_OK); e != nil {
			return e
		}
	}
	return nil
}
func readOnly(path string, dir bool) error {
	var st unix.Stat_t
	if e := unix.Lstat(path, &st); e != nil {
		return e
	}
	kind := uint32(unix.S_IFREG)
	if dir {
		kind = unix.S_IFDIR
	}
	if uint32(st.Mode)&unix.S_IFMT != kind || int(st.Uid) == os.Geteuid() || st.Mode&0022 != 0 {
		return fmt.Errorf("Gallery reader does not have a protected path: %s", path)
	}
	e := unix.Access(path, unix.W_OK)
	if errors.Is(e, unix.EACCES) || errors.Is(e, unix.EROFS) {
		return nil
	}
	if e != nil {
		return e
	}
	return fmt.Errorf("Gallery reader has write access: %s", path)
}

// ReaderConfig checks the canonical target, not an alias in a private
// configuration directory. The add-on must not control its own policy root.
func ReaderConfig(path string) error {
	if !canonical(path) {
		return errors.New("invalid Gallery configuration path")
	}
	if e := readOnly(path, false); e != nil {
		return e
	}
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		if e := readOnly(p, true); e != nil {
			return e
		}
		if p == "/" {
			break
		}
	}
	return nil
}
