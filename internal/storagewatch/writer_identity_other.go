//go:build !linux && !openbsd

package storagewatch

import "os"

// Format tests only; server admission is unsupported on these systems.
func writerIdentitySafe(file, parent os.FileInfo) bool { return true }
