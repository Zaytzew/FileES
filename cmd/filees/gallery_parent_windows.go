package main

import (
	"context"
	"golang.org/x/sys/windows"
	"os"
)

// Keep a kernel handle to the launching process, not a reusable numeric PID.
// This also cancels a blocked handshake or an upload stuck in flow control.
func watchGalleryParent(ctx context.Context, cancel context.CancelFunc) error {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(os.Getppid()))
	if err != nil {
		return err
	}
	go func() {
		defer windows.CloseHandle(h)
		for ctx.Err() == nil {
			result, err := windows.WaitForSingleObject(h, 500)
			if err != nil || result != uint32(windows.WAIT_TIMEOUT) {
				cancel()
				return
			}
		}
	}()
	return nil
}
