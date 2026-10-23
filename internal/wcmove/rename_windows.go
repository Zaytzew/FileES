//go:build windows

package wcmove

import "os"

// Windows refuses replacing an existing directory, including an empty one.
func renameNoReplace(source, target string) error { return os.Rename(source, target) }
