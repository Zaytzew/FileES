//go:build windows

package snapshotfile

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// Other processes do not participate in our path gate. Retry only transient
// Windows sharing/access errors, without deleting the old snapshot or hiding
// a persistent ACL/read-only fault. Twenty calls, at most nineteen pauses.
func replace(temporary, destination string) error {
	return replaceWindows(temporary, destination, os.Rename, time.Sleep)
}

func replaceWindows(temporary, destination string, rename func(string, string) error, sleep func(time.Duration)) error {
	var err error
	for attempt := 0; attempt < 20; attempt++ {
		err = rename(temporary, destination)
		if err == nil || (!errors.Is(err, windows.ERROR_ACCESS_DENIED) &&
			!errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_LOCK_VIOLATION)) {
			return err
		}
		if attempt < 19 {
			sleep(5 * time.Millisecond)
		}
	}
	return err
}
