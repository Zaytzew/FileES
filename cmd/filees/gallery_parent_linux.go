package main

import (
	"context"
	"os"
	"time"
)

func watchGalleryParent(ctx context.Context, cancel context.CancelFunc) error {
	parent := os.Getppid()
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if os.Getppid() != parent {
					cancel()
					return
				}
			}
		}
	}()
	return nil
}
