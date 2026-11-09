//go:build !windows && !linux

package commit

import (
	"errors"
	"os"
)

func openReceivedDirectory(path string) (*os.File, error) {
	return nil, errors.New("received directory identity unavailable on this platform")
}
func receivedDirectoryFileID(f *os.File) (string, error) {
	return "", errors.New("received directory identity unavailable on this platform")
}
