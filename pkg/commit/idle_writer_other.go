//go:build !windows

package commit

const idleWriterScheduling = false

// No equivalent share-mode observation: use normal native inspection.
func emptyIdleWriterRecord(string) bool { return false }
