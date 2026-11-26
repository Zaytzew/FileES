//go:build !windows

package watcher

func openScanHint(string) scanHint { return nil } // unchanged periodic scan
