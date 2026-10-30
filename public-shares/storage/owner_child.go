package storage

import (
	"errors"
	"os/exec"
	"runtime"
)

// Inherit arranges for a trusted child to retain the same lifetime lock after
// exec, including when the parent dies without running its cleanup. Call before
// Start, while Owner remains open; do not Close concurrently. The descriptor is
// deliberately not unlocked on Close: the kernel releases it after the last
// parent/child reference closes. This is not a PID-based liveness claim.
func (o *Owner) Inherit(command *exec.Cmd) error {
	if runtime.GOOS == "windows" {
		return errors.New("resident lock inheritance requires a Unix server")
	}
	if o == nil || o.file == nil || command == nil || command.Process != nil {
		return errors.New("resident lock inheritance requires a live owner and an unstarted child")
	}
	if _, err := o.file.Stat(); err != nil {
		return err
	}
	for _, f := range command.ExtraFiles {
		if f == o.file {
			return errors.New("resident lock already inherited")
		}
	}
	command.ExtraFiles = append(command.ExtraFiles, o.file)
	return nil
}
