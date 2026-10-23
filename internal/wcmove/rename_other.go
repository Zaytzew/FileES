//go:build !linux && !windows

package wcmove

import "errors"

func availableSpace(path string) (int64, error) {
	return 0, errors.New("cross-volume transfer is not supported on this platform")
}

func renameNoReplace(source, target string) error {
	return errors.New("cross-volume transfer requires an atomic no-replace directory rename on this platform")
}
