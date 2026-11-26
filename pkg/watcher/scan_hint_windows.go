package watcher

import (
	"encoding/binary"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// Owned by the scanner loop. One bounded outstanding directory notification;
// no helper, thread per root, file-content access or network subscription.
type directoryHint struct {
	path       string
	dir, event windows.Handle
	id         windows.ByHandleFileInformation
	pin        runtime.Pinner
	io         windows.Overlapped
	buf        [32 * 1024]byte
	pending    bool
}

func openScanHint(path string) scanHint {
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || windows.GetDriveType(windows.StringToUTF16Ptr(volume+`\`)) != windows.DRIVE_FIXED {
		return nil
	}
	h := &directoryHint{path: path}
	var err error
	h.dir, err = h.open(windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES, windows.FILE_FLAG_OVERLAPPED)
	if err != nil {
		return nil
	}
	if windows.GetFileInformationByHandle(h.dir, &h.id) != nil || h.id.FileIndexLow|h.id.FileIndexHigh == 0 {
		windows.CloseHandle(h.dir)
		return nil
	}
	h.event, err = windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(h.dir)
		return nil
	}
	h.pin.Pin(&h.buf[0])
	h.pin.Pin(&h.io)
	if !h.arm() {
		h.close()
		return nil
	}
	return h
}

func (h *directoryHint) open(access, flags uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(h.path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|flags, 0)
}

func (h *directoryHint) arm() bool {
	h.io = windows.Overlapped{HEvent: h.event}
	if windows.ResetEvent(h.event) != nil {
		return false
	}
	const mask = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME | windows.FILE_NOTIFY_CHANGE_ATTRIBUTES | windows.FILE_NOTIFY_CHANGE_SIZE | windows.FILE_NOTIFY_CHANGE_LAST_WRITE | windows.FILE_NOTIFY_CHANGE_SECURITY
	err := windows.ReadDirectoryChanges(h.dir, &h.buf[0], uint32(len(h.buf)), true, mask, nil, &h.io, 0)
	h.pending = err == nil || err == windows.ERROR_IO_PENDING
	return h.pending
}

func (h *directoryHint) sameRoot() bool {
	f, err := h.open(windows.FILE_READ_ATTRIBUTES, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(f)
	var id windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(f, &id) == nil && id.VolumeSerialNumber == h.id.VolumeSerialNumber &&
		id.FileIndexHigh == h.id.FileIndexHigh && id.FileIndexLow == h.id.FileIndexLow
}

func (h *directoryHint) changed() bool {
	if !h.pending {
		return true
	}
	if !h.sameRoot() {
		h.close()
		return true
	}
	// Drain private bookkeeping that preceded an edit without postponing the
	// edit by a tick per completed buffer. Saturation always requests a scan.
	for range 8 {
		var n uint32
		err := windows.GetOverlappedResult(h.dir, &h.io, &n, false)
		if err == windows.ERROR_IO_INCOMPLETE {
			return false
		}
		h.pending = false
		if err != nil && err != windows.ERROR_NOTIFY_ENUM_DIR {
			h.close()
			return true
		}
		dirty := err != nil || n > uint32(len(h.buf)) || relevantNotification(h.buf[:n])
		if !h.arm() {
			h.close()
			return true
		}
		if dirty {
			return true
		}
	}
	return true
}

// A malformed/empty buffer is never evidence of silence. Ignore only the
// scanner's private churn; tickets, ignore policy and durable baseline wake it.
func relevantNotification(b []byte) bool {
	for len(b) >= 12 {
		next := int(binary.LittleEndian.Uint32(b))
		action := binary.LittleEndian.Uint32(b[4:])
		n := int(binary.LittleEndian.Uint32(b[8:]))
		if action < 1 || action > 5 || n <= 0 || n%2 != 0 || n > len(b)-12 {
			return true
		}
		u := make([]uint16, n/2)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(b[12+i*2:])
		}
		p := string(utf16.Decode(u))
		if !strings.HasPrefix(p, `.svn\`) && (!strings.HasPrefix(p, `.filees\`) || p == `.filees\tickets` ||
			strings.HasPrefix(p, `.filees\tickets\`) || p == `.filees\user_ignore.cfg` ||
			p == `.filees\state` && action != windows.FILE_ACTION_MODIFIED ||
			p == `.filees\state\manifest.json` || p == `.filees\state\commit.busy`) {
			return true
		}
		if next == 0 {
			return false
		}
		if next%4 != 0 || next < 12+n || next > len(b)-12 {
			return true
		}
		b = b[next:]
	}
	return true
}

func (h *directoryHint) close() {
	if h.event == 0 {
		return
	}
	if h.pending {
		_ = windows.CancelIoEx(h.dir, &h.io)
		var n uint32
		_ = windows.GetOverlappedResult(h.dir, &h.io, &n, true)
		h.pending = false
	}
	windows.CloseHandle(h.dir)
	windows.CloseHandle(h.event)
	h.event = 0
	h.pin.Unpin()
}
