//go:build windows

package snapshotfile

import (
	"errors"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsReplacementRetriesOnlySharingAccessAndLockErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		retry bool
	}{
		{"access", windows.ERROR_ACCESS_DENIED, true},
		{"sharing", windows.ERROR_SHARING_VIOLATION, true},
		{"lock", windows.ERROR_LOCK_VIOLATION, true},
		{"disk-full", windows.ERROR_DISK_FULL, false},
		{"missing", windows.ERROR_FILE_NOT_FOUND, false},
		{"other", errors.New("permanent failure"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, sleeps := 0, 0
			failure := &os.LinkError{Op: "rename", Old: "tmp", New: "cache", Err: tc.cause}
			err := replaceWindows("tmp", "cache", func(old, next string) error {
				calls++
				if old != "tmp" || next != "cache" {
					t.Fatal("retry changed the replacement targets")
				}
				if calls <= 2 {
					return failure
				}
				return nil
			}, func(delay time.Duration) {
				if delay != 5*time.Millisecond {
					t.Fatal("unexpected retry delay")
				}
				sleeps++
			})
			if tc.retry {
				if err != nil || calls != 3 || sleeps != 2 {
					t.Fatalf("retry result: err=%v calls=%d sleeps=%d", err, calls, sleeps)
				}
			} else if err != failure || calls != 1 || sleeps != 0 {
				t.Fatalf("permanent result: err=%v calls=%d sleeps=%d", err, calls, sleeps)
			}
		})
	}
}

func TestPersistentWindowsFailureIsBoundedAndPreservesOriginalError(t *testing.T) {
	calls, sleeps := 0, 0
	failure := &os.LinkError{Op: "rename", Old: "tmp", New: "cache", Err: windows.ERROR_ACCESS_DENIED}
	err := replaceWindows("tmp", "cache", func(string, string) error {
		calls++
		return failure
	}, func(time.Duration) { sleeps++ })
	if err != failure || calls != 20 || sleeps != 19 {
		t.Fatalf("persistent result: err=%v calls=%d sleeps=%d", err, calls, sleeps)
	}
}
