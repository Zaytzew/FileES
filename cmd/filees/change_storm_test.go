package main

import (
	"filees/pkg/commit"
	"filees/pkg/talk"
	"testing"
)

func TestStormStartupDoesNotUpdateBeforeQuietVerification(t *testing.T) {
	s := &commit.Service{SyncHeld: func() bool { return true }}
	// No SVN client: startup must defer before cleanup/status/update.
	if recoverReadWriteWorkingCopy(t.Context(), nil, t.TempDir(), s, nil, talk.With("storm-test")) {
		t.Fatal("startup updated a storm-held folder")
	}
}
