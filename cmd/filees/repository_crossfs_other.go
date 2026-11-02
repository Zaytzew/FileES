//go:build !windows || nocfapi

package main

import (
	"context"
	"errors"
	"filees/internal/wcmove"
	"filees/pkg/localrepo"
)

func openAnchorRelocationMove(context.Context, localrepo.Record, string, string) (*wcmove.Move, error) {
	return nil, errors.New("Cloud Files cross-volume relocation requires Windows CFAPI support")
}

func preflightAnchorRelocationMove(context.Context, localrepo.Record) error {
	return errors.New("Cloud Files cross-volume relocation requires Windows CFAPI support")
}

func prepareAnchorRelocationBinding(localrepo.Record, *wcmove.Move) error {
	return errors.New("Cloud Files root rebinding requires Windows CFAPI support")
}

func finishAnchorRelocationBinding(localrepo.Record, *wcmove.Move) error {
	return errors.New("Cloud Files root rebinding requires Windows CFAPI support")
}
