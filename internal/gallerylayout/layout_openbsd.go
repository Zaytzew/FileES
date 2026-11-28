// Package gallerylayout prepares the single-realm OpenBSD preview. It never
// changes permissions of pre-existing objects or traverses symbolic links.
package gallerylayout

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func canonical(s string) bool { return filepath.IsAbs(s) && s != "/" && filepath.Clean(s) == s }
func canonicalRealm(s string) bool {
	u, e := uuid.Parse(s)
	return e == nil && u != uuid.Nil && u.String() == s
}
func Local(path string) error {
	if !canonical(path) {
		return errors.New("invalid Gallery path")
	}
	real, e := filepath.EvalSymlinks(path)
	if e != nil {
		return e
	}
	if real != path {
		return fmt.Errorf("Gallery path is aliased: %s", path)
	}
	info, e := os.Stat(path)
	if e != nil {
		return e
	}
	if !info.IsDir() {
		return errors.New("Gallery path is not a directory")
	}
	var fs unix.Statfs_t
	if e = unix.Statfs(path, &fs); e != nil {
		return e
	}
	if fs.F_flags&unix.MNT_LOCAL == 0 {
		return errors.New("Gallery requires local storage")
	}
	return nil
}

// Hold each trusted ancestor by fd; don't resolve a checked name again as root.
func parent(path string, uid int) (int, error) {
	fd, e := unix.Open("/", dirFlags, 0)
	if e != nil {
		return -1, e
	}
	for _, name := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if name == "" {
			continue
		}
		next, e := unix.Openat(fd, name, dirFlags, 0)
		unix.Close(fd)
		if e != nil {
			return -1, e
		}
		fd = next
		var st unix.Stat_t
		e = unix.Fstat(fd, &st)
		if e != nil || st.Mode&0022 != 0 || (st.Uid != 0 && int(st.Uid) != uid) {
			unix.Close(fd)
			return -1, fmt.Errorf("untrusted Gallery ancestor: %s", name)
		}
	}
	return fd, nil
}
func ensure(fd int, name string, uid, gid int, mode uint32) (int, error) {
	e := unix.Mkdirat(fd, name, 0700)
	created := e == nil
	if e != nil && !errors.Is(e, unix.EEXIST) {
		return -1, e
	}
	d, e := unix.Openat(fd, name, dirFlags, 0)
	if e != nil {
		return -1, e
	}
	fail := func(e error) (int, error) { unix.Close(d); return -1, e }
	if created {
		var fresh unix.Stat_t
		if e = unix.Fstat(d, &fresh); e != nil || int(fresh.Uid) != os.Geteuid() || fresh.Mode&0077 != 0 {
			return fail(errors.New("untrusted new Gallery directory"))
		}
		if int(fresh.Uid) != uid || int(fresh.Gid) != gid {
			if e = unix.Fchown(d, uid, gid); e != nil {
				return fail(e)
			}
		}
		if e = unix.Fchmod(d, mode); e != nil {
			return fail(e)
		}
	}
	var st unix.Stat_t
	if e = unix.Fstat(d, &st); e != nil {
		return fail(e)
	}
	if int(st.Uid) != uid || int(st.Gid) != gid || uint32(st.Mode)&07777 != mode {
		return fail(fmt.Errorf("refusing existing Gallery directory with unexpected owner, group or mode: %s", name))
	}
	var fs unix.Statfs_t
	if e = unix.Fstatfs(d, &fs); e != nil {
		return fail(e)
	}
	if fs.F_flags&unix.MNT_LOCAL == 0 {
		return fail(errors.New("non-local Gallery directory"))
	}
	if e = unix.Fsync(d); e != nil {
		return fail(e)
	}
	if e = unix.Fsync(fd); e != nil {
		return fail(e)
	}
	return d, nil
}

// Only the two dedicated directories and the selected realm can be created.
// The private state never inherits the reader group.
func Prepare(view, activation, realm string, writer, readerGroup, privateGroup int) error {
	var e error
	if !canonicalRealm(realm) || writer <= 0 || readerGroup <= 0 || privateGroup < 0 || privateGroup == readerGroup || !canonical(view) || filepath.Base(view) != "gallery-view" || !canonical(activation) || view == activation || strings.HasPrefix(view, activation+"/") || strings.HasPrefix(activation, view+"/") {
		return errors.New("invalid Gallery layout")
	}
	for _, p := range []string{filepath.Dir(view), activation} {
		if e = Local(p); e != nil {
			return e
		}
	}
	vp, e := parent(filepath.Dir(view), writer)
	if e != nil {
		return e
	}
	defer unix.Close(vp)
	ap, e := parent(activation, writer)
	if e != nil {
		return e
	}
	defer unix.Close(ap)
	v, e := ensure(vp, "gallery-view", writer, readerGroup, 0710)
	if e != nil {
		return e
	}
	vf := os.NewFile(uintptr(v), "gallery-view")
	defer vf.Close()
	names, e := vf.Readdirnames(2)
	if len(names) > 1 || (len(names) == 1 && names[0] != realm) {
		return errors.New("different realm or unexpected entry under gallery-view")
	}
	if e != nil && !errors.Is(e, io.EOF) {
		return e
	}
	d, e := ensure(v, realm, writer, readerGroup, 0750)
	if e != nil {
		return e
	}
	unix.Close(d)
	d, e = ensure(ap, "gallery-publication", writer, privateGroup, 0700)
	if e != nil {
		return e
	}
	return unix.Close(d)
}
