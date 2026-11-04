//go:build windows && !nocfapi

package main

import (
	"filees/pkg/localrepo"
	"fmt"
	"golang.org/x/sys/windows"
)

func guardAnchorObservationRoot(record localrepo.Record) (string, func(), error) {
	guards, err := guardAnchorReleaseDirectories(record.LocalPath, record.LocalPath)
	if err != nil {
		return "", nil, err
	}
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(guards[len(guards)-1], &info); err != nil {
		closeAnchorReleaseGuards(guards)
		return "", nil, err
	}
	return fmt.Sprint(anchorReleaseID(info)), func() { closeAnchorReleaseGuards(guards) }, nil
}
