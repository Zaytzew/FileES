//go:build windows && !nocfapi

// Package cfmove transfers online-only placeholders and fully resident files
// without recalling bytes. An intermediate/unknown state refuses safely.
package cfmove

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"filees/internal/wcmove"
	"golang.org/x/sys/windows"
)

type Adapter struct {
	helper   string
	identity []byte
}

func New(helper, identity string) (*Adapter, error) {
	if !filepath.IsAbs(helper) || !strings.Contains(identity, "\x1f") {
		return nil, errors.New("CFAPI move requires bound identity and absolute helper")
	}
	u, err := windows.UTF16FromString(identity)
	if err != nil {
		return nil, err
	}
	b := make([]byte, len(u)*2)
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[i*2:], c)
	}
	return &Adapter{helper: helper, identity: b}, nil
}

var api = windows.NewLazySystemDLL("cldapi.dll")
var expose = windows.NewLazySystemDLL("ntdll.dll").NewProc("RtlSetThreadPlaceholderCompatibilityMode")
var getRoot = api.NewProc("CfGetSyncRootInfoByHandle")
var getInfo = api.NewProc("CfGetPlaceholderInfo")
var getRanges = api.NewProc("CfGetPlaceholderRangeInfo")
var create = api.NewProc("CfCreatePlaceholders")
var convert = api.NewProc("CfConvertToPlaceholder")
var pin = api.NewProc("CfSetPinState")
var inSync = api.NewProc("CfSetInSyncState")

type rootInfo struct {
	ID                                              int64
	Hydration, Population, InSync, Hardlink, Status uint32
	Name, Version                                   [256]uint16
	Length                                          uint32
	Identity                                        [4096]byte
}
type placeholderInfo struct {
	OnDisk, Validated, Modified, Properties int64
	Pin, Sync                               uint32
	ID, RootID                              int64
	Length                                  uint32
	Identity                                [4096]byte
}
type fileRange struct{ Offset, Length int64 }
type basicInfo struct {
	Creation, Access, Write, Change int64
	Attributes                      uint32
	_                               uint32
}
type metadata struct {
	Identity          []byte
	Pin, Sync         uint32
	Directory, Remote bool
	Size              int64
	Hash              string
	Creation, Write   int64
	Attributes        uint32
	Streams           []stream `json:",omitempty"`
}
type createInfo struct {
	Name                  *uint16
	Basic                 basicInfo
	Size                  int64
	Identity              *byte
	IdentityLength, Flags uint32
	Result                int32
	_                     uint32
	USN                   int64
}

func hrError(op string, hr uintptr) error {
	if int32(hr) < 0 {
		return fmt.Errorf("%s: HRESULT 0x%08X", op, uint32(hr))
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
func open(path string, access uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(longPath(path))
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT|0x00100000, 0) // OPEN_NO_RECALL
}
func root(h windows.Handle) (*rootInfo, error) {
	var r rootInfo
	var n uint32
	hr, _, _ := getRoot.Call(uintptr(h), 1, uintptr(unsafe.Pointer(&r)), unsafe.Sizeof(r), uintptr(unsafe.Pointer(&n)))
	if err := hrError("query sync root", hr); err != nil {
		return nil, err
	}
	if r.Length > uint32(len(r.Identity)) || n < uint32(unsafe.Offsetof(r.Identity))+r.Length {
		return nil, errors.New("truncated sync root identity")
	}
	return &r, nil
}
func (a *Adapter) owner(h windows.Handle, exact bool) error {
	r, err := root(h)
	if err != nil {
		return err
	}
	if windows.UTF16ToString(r.Name[:]) != "FileES" || !bytes.Equal(r.Identity[:r.Length], a.identity) {
		return errors.New("foreign or different FileES sync root")
	}
	if exact {
		var id windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &id); err != nil {
			return err
		}
		if uint64(r.ID) != (uint64(id.FileIndexHigh)<<32 | uint64(id.FileIndexLow)) {
			return errors.New("nested sync root is not the expected point")
		}
	}
	return nil
}
func (a *Adapter) ValidateRoot(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h, err := open(path, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return a.owner(h, true)
}
func (a *Adapter) Check(path string, st fs.FileInfo) error {
	p, err := windows.UTF16PtrFromString(longPath(path))
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	previous, _, _ := expose.Call(2)
	defer expose.Call(uintptr(uint8(previous)))
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		return err
	}
	if attrs&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_OFFLINE|0x00400000|0x00040000) == 0 {
		if !st.IsDir() && !st.Mode().IsRegular() {
			return errors.New("special file in Cloud Files move")
		}
		return nil
	}
	h, err := open(path, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	if err = a.owner(h, false); err != nil {
		return err
	}
	_, cloud, err := info(h)
	if err != nil {
		return err
	}
	if cloud {
		return nil
	}
	return a.owner(h, true)
}
func info(h windows.Handle) (*placeholderInfo, bool, error) {
	var p placeholderInfo
	var n uint32
	hr, _, _ := getInfo.Call(uintptr(h), 1, uintptr(unsafe.Pointer(&p)), unsafe.Sizeof(p), uintptr(unsafe.Pointer(&n)))
	if uint32(hr) == 0x80070178 {
		return nil, false, nil
	} // ERROR_NOT_A_CLOUD_FILE
	if err := hrError("query placeholder", hr); err != nil {
		return nil, false, err
	}
	if p.Length == 0 && p.ID == p.RootID {
		return nil, false, nil
	}
	if p.Length == 0 || p.Length > uint32(len(p.Identity)) || n < uint32(unsafe.Offsetof(p.Identity))+p.Length {
		return nil, false, fmt.Errorf("invalid placeholder identity: size=%d returned=%d file=%d root=%d", p.Length, n, p.ID, p.RootID)
	}
	return &p, true, nil
}
func (a *Adapter) Describe(ctx context.Context, path string, st fs.FileInfo) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	h, err := open(path, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return "", 0, err
	}
	defer windows.CloseHandle(h)
	p, cloud, err := info(h)
	if err != nil || !cloud {
		if err == nil && st.IsDir() {
			list, e := streams(h)
			if e != nil {
				return "", 0, e
			}
			if len(list) != 0 {
				return "", 0, errors.New("directory alternate streams require separate migration")
			}
		}
		return "", 0, err
	}
	if err = a.owner(h, false); err != nil {
		return "", 0, err
	}
	var b basicInfo
	if err = windows.GetFileInformationByHandleEx(h, 0, (*byte)(unsafe.Pointer(&b)), uint32(unsafe.Sizeof(b))); err != nil {
		return "", 0, err
	}
	dir := b.Attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	m := metadata{Identity: append([]byte(nil), p.Identity[:p.Length]...), Pin: p.Pin, Sync: p.Sync, Directory: dir, Size: st.Size(), Attributes: b.Attributes & (windows.FILE_ATTRIBUTE_READONLY | windows.FILE_ATTRIBUTE_HIDDEN | windows.FILE_ATTRIBUTE_SYSTEM | windows.FILE_ATTRIBUTE_ARCHIVE)}
	if p.Properties != 0 {
		return "", 0, errors.New("placeholder property blobs require separate migration")
	}
	list, err := streams(h)
	if err != nil {
		return "", 0, err
	}
	var resident int64
	if dir {
		m.Size = 0
		m.Sync = 0
	} else {
		m.Creation, m.Write = b.Creation, b.Write
		if p.OnDisk == 0 && p.Modified == 0 && p.Pin != 4 {
			m.Remote = true
		} else {
			if !fullyResident(h, m.Size) {
				return "", 0, fmt.Errorf("partially downloaded file must finish or be released before relocation: %s", path)
			}
			m.Hash, err = hashResident(ctx, path)
			if err != nil {
				return "", 0, err
			}
			resident = m.Size
		}
	}
	if (dir || m.Remote) && len(list) != 0 {
		return "", 0, errors.New("remote placeholder or directory has alternate streams; relocation refused without hydration")
	}
	m.Streams, err = streamHashes(ctx, path, list)
	if err != nil {
		return "", 0, err
	}
	for _, s := range m.Streams {
		if s.Size > int64(^uint64(0)>>1)-resident {
			return "", 0, errors.New("stream size overflow")
		}
		resident += s.Size
	}
	raw, err := json.Marshal(m)
	return string(raw), resident, err
}
func fullyResident(h windows.Handle, size int64) bool {
	if size == 0 {
		return true
	}
	var ranges [2]fileRange
	var n uint32
	hr, _, _ := getRanges.Call(uintptr(h), 1, 0, uintptr(size), uintptr(unsafe.Pointer(&ranges)), unsafe.Sizeof(ranges), uintptr(unsafe.Pointer(&n))) // ONDISK=1
	return int32(hr) >= 0 && n == uint32(unsafe.Sizeof(fileRange{})) && ranges[0].Offset == 0 && ranges[0].Length >= size
}
func hashResident(ctx context.Context, path string) (string, error) {
	h, err := open(path, windows.GENERIC_READ)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	hash := sha256.New()
	buf := make([]byte, 256<<10)
	for {
		if err = ctx.Err(); err != nil {
			return "", err
		}
		n, e := f.Read(buf)
		if n > 0 {
			hash.Write(buf[:n])
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", e
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
func (a *Adapter) helperCall(ctx context.Context, verb, path string) error {
	args := []string{verb, "--root", path}
	if verb == "register" {
		u := make([]uint16, len(a.identity)/2)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(a.identity[i*2:])
		}
		args = append(args, "--identity", windows.UTF16ToString(u))
	}
	raw, err := exec.CommandContext(ctx, a.helper, args...).Output()
	var answer struct {
		OK             bool `json:"ok"`
		Error, HResult string
	}
	if json.Unmarshal(raw, &answer) != nil || !answer.OK {
		return fmt.Errorf("CFAPI relocation %s: %s %s: %v", verb, answer.Error, answer.HResult, err)
	}
	return nil
}
func (a *Adapter) PrepareRoot(ctx context.Context, path string) error {
	if a.ValidateRoot(ctx, path) == nil {
		return nil
	}
	h, err := open(path, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	r, e := root(h)
	windows.CloseHandle(h)
	if e == nil || r != nil {
		return errors.New("refusing to overwrite target sync root")
	}
	if !strings.Contains(e.Error(), "0x80070186") {
		return e
	}
	name, err := windows.UTF16PtrFromString(longPath(path))
	if err != nil {
		return err
	}
	attrs, err := windows.GetFileAttributes(name)
	if err != nil {
		return err
	}
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("unverifiable target reparse root")
	}
	if err = a.helperCall(ctx, "register", path); err != nil {
		return err
	}
	return a.ValidateRoot(ctx, path)
}
func (a *Adapter) Copy(ctx context.Context, source, target, description string) error {
	var m metadata
	if err := json.Unmarshal([]byte(description), &m); err != nil {
		return err
	}
	if len(m.Identity) == 0 || len(m.Identity) > 4096 {
		return errors.New("invalid transfer identity")
	}
	if m.Directory || m.Remote {
		parent, err := windows.UTF16PtrFromString(longPath(filepath.Dir(target)))
		if err != nil {
			return err
		}
		name, err := windows.UTF16PtrFromString(filepath.Base(target))
		if err != nil {
			return err
		}
		c := createInfo{Name: name, Size: m.Size, Identity: &m.Identity[0], IdentityLength: uint32(len(m.Identity)), Flags: 2, Basic: basicInfo{Creation: m.Creation, Write: m.Write, Attributes: m.Attributes}}
		if m.Directory {
			c.Basic.Attributes = windows.FILE_ATTRIBUTE_DIRECTORY
			c.Flags |= 1
		}
		var n uint32
		hr, _, _ := create.Call(uintptr(unsafe.Pointer(parent)), uintptr(unsafe.Pointer(&c)), 1, 1, uintptr(unsafe.Pointer(&n)))
		runtime.KeepAlive(parent)
		runtime.KeepAlive(name)
		runtime.KeepAlive(m.Identity)
		if err = hrError("create relocation placeholder", hr); err != nil {
			return err
		}
		if c.Result < 0 || n != 1 {
			return fmt.Errorf("placeholder creation failed: 0x%08X", uint32(c.Result))
		}
	} else {
		// Deny writers, replacement and dehydration from the residency proof
		// until native copying finishes; never let CopyFileEx recall a range
		// which changed to online-only after the initial manifest was taken.
		name, err := windows.UTF16PtrFromString(longPath(source))
		if err != nil {
			return err
		}
		guard, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|0x00100000, 0)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(guard)
		if !fullyResident(guard, m.Size) {
			return errors.New("source is no longer fully resident")
		}
		current, err := os.Lstat(source)
		if err != nil {
			return err
		}
		snapshot, _, err := a.Describe(ctx, source, current)
		if err != nil {
			return err
		}
		if snapshot != description {
			return errors.New("resident source changed before copy")
		}
		st, err := os.Lstat(source)
		if err != nil {
			return err
		}
		if err = wcmove.CopyResidentFile(ctx, source, target, st.Mode()); err != nil {
			return err
		}
		h, err := open(target, windows.FILE_READ_ATTRIBUTES|windows.WRITE_DAC)
		if err != nil {
			return err
		}
		flags := uintptr(0)
		if m.Sync == 1 {
			flags |= 1
		}
		if m.Pin == 4 {
			flags |= 8
		}
		hr, _, _ := convert.Call(uintptr(h), uintptr(unsafe.Pointer(&m.Identity[0])), uintptr(len(m.Identity)), flags, 0, 0)
		runtime.KeepAlive(m.Identity)
		windows.CloseHandle(h)
		if err = hrError("convert resident relocation file", hr); err != nil {
			return err
		}
	}
	return a.restore(ctx, target, m)
}

func (a *Adapter) Finalize(ctx context.Context, target, description string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var m metadata
	if err := json.Unmarshal([]byte(description), &m); err != nil {
		return err
	}
	st, err := os.Lstat(target)
	if err != nil {
		return err
	}
	actual, _, err := a.Describe(ctx, target, st)
	if err != nil {
		return err
	}
	var got metadata
	if err = json.Unmarshal([]byte(actual), &got); err != nil {
		return err
	}
	// A rename under TRACK_ALL clears in-sync. Only that expected difference
	// may be repaired; bytes, identity, pin, size and timestamps must agree.
	wantSync := m.Sync
	m.Sync = 0
	got.Sync = 0
	x, _ := json.Marshal(m)
	y, _ := json.Marshal(got)
	if !bytes.Equal(x, y) {
		return errors.New("placeholder changed before final state restoration")
	}
	m.Sync = wantSync
	return a.restore(ctx, target, m)
}

func (a *Adapter) restore(ctx context.Context, target string, m metadata) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h, err := open(target, windows.FILE_READ_ATTRIBUTES|windows.WRITE_DAC|windows.FILE_WRITE_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	b := basicInfo{Creation: m.Creation, Write: m.Write, Attributes: m.Attributes}
	if m.Directory {
		b.Attributes |= windows.FILE_ATTRIBUTE_DIRECTORY
	}
	if err = windows.SetFileInformationByHandle(h, 0, (*byte)(unsafe.Pointer(&b)), uint32(unsafe.Sizeof(b))); err != nil {
		return err
	}
	hr, _, _ := pin.Call(uintptr(h), uintptr(m.Pin), 0, 0)
	if err = hrError("restore pin state", hr); err != nil {
		return err
	}
	hr, _, _ = inSync.Call(uintptr(h), uintptr(m.Sync), 0, 0)
	if err = hrError("restore in-sync state", hr); err != nil {
		return err
	}
	return nil
}
func (a *Adapter) Remove(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if err = a.Check(path, st); err != nil {
		return err
	}
	h, err := open(path, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var b basicInfo
	if err = windows.GetFileInformationByHandleEx(h, 0, (*byte)(unsafe.Pointer(&b)), uint32(unsafe.Sizeof(b))); err != nil {
		return err
	}
	if b.Attributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		writable := b
		writable.Attributes &^= windows.FILE_ATTRIBUTE_READONLY
		if err = windows.SetFileInformationByHandle(h, 0, (*byte)(unsafe.Pointer(&writable)), uint32(unsafe.Sizeof(writable))); err != nil {
			return err
		}
	}
	deleteFile := byte(1)
	err = windows.SetFileInformationByHandle(h, 4, &deleteFile, 1)
	if err != nil && b.Attributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		_ = windows.SetFileInformationByHandle(h, 0, (*byte)(unsafe.Pointer(&b)), uint32(unsafe.Sizeof(b)))
	}
	return err
}
func (a *Adapter) RetireRoot(ctx context.Context, path string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("refuse unregister of nonempty retained point")
	}
	if err := a.ValidateRoot(ctx, path); err != nil {
		if !strings.Contains(err.Error(), "0x80070186") {
			return err
		}
		st, e := os.Lstat(path)
		if e != nil {
			return e
		}
		if e = a.Check(path, st); e != nil {
			return e
		}
	}
	return a.helperCall(ctx, "unregister", path)
}

// Preflight checks residency and ownership without reading any file content,
// before the durable transfer receipt makes the operation forward-only.
func (a *Adapter) Preflight(ctx context.Context, source string) error {
	if err := a.ValidateRoot(ctx, source); err != nil {
		return err
	}
	return filepath.WalkDir(source, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if err = a.Check(path, st); err != nil {
			return err
		}
		h, err := open(path, windows.FILE_READ_ATTRIBUTES)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(h)
		if st.IsDir() {
			list, e := streams(h)
			if e != nil {
				return e
			}
			if len(list) != 0 {
				return errors.New("directory alternate streams require separate migration")
			}
		}
		p, cloud, err := info(h)
		if err != nil || !cloud {
			return err
		}
		if p.Properties != 0 {
			return errors.New("placeholder property blobs require separate migration")
		}
		list, err := streams(h)
		if err != nil {
			return err
		}
		if len(list) != 0 && (st.IsDir() || p.OnDisk == 0) {
			return errors.New("remote placeholder or directory has alternate streams; relocation refused without hydration")
		}
		if st.IsDir() {
			return nil
		}
		if p.OnDisk == 0 && p.Modified == 0 && p.Pin != 4 {
			return nil
		}
		if !fullyResident(h, st.Size()) {
			return fmt.Errorf("partially downloaded file must finish or be released before relocation: %s", path)
		}
		return nil
	})
}
