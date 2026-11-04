//go:build !windows && !nocfapi

package main

import "filees/pkg/localrepo"

// CFAPI effects are Windows-only; portable observer tests use os.SameFile.
func guardAnchorObservationRoot(localrepo.Record) (string, func(), error) { return "", func() {}, nil }
