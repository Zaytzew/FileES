//go:build !windows && !linux

package commit

import "errors"

func installOfflineVersion(live, incoming, saved string) error { return errors.ErrUnsupported }
