//go:build !windows

package snapshotfile

import "os"

func replace(temporary, destination string) error {
	return os.Rename(temporary, destination)
}
