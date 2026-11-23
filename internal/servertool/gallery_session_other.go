//go:build !linux && !openbsd

package servertool

import "io"

func RunClientGallerySessionChild([]string, io.Writer) int { return ExitUnavailable }
