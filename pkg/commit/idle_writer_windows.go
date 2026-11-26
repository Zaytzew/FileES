package commit

import (
	"path/filepath"

	"golang.org/x/sys/windows"
)

const idleWriterScheduling = true

// Scheduling hint ONLY. A nonblocking shared lock on byte zero overlaps the
// native APR exclusive lease even for an empty file. Keep normal sharing: an
// arriving writer sees lock contention, not an unexpected open failure.
func emptyIdleWriterRecord(wc string) bool {
	name, err := windows.UTF16PtrFromString(filepath.Join(wc, ".svn", "filees-native-writer-v1"))
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var overlapped windows.Overlapped
	if windows.LockFileEx(h, windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped) != nil {
		return false
	}
	defer windows.UnlockFileEx(h, 0, 1, 0, &overlapped)
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(h, &info) == nil && info.NumberOfLinks == 1 &&
		info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) == 0 &&
		info.FileSizeHigh == 0 && info.FileSizeLow == 0
}
