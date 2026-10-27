package client

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPullPauseMailboxPreservesContextAndRemovesOnlyPrivateControl(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	signal := make(chan struct{})
	env, finish, requested, forced, err := nativePullMailbox(ctx, signal, cancel)
	if err != nil {
		t.Fatal(err)
	}
	path := strings.TrimPrefix(env[0], "FILEES_SVN_PULL_PAUSE=")
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) != 37 || raw[0] != '0' {
		t.Fatal(string(raw), err)
	}
	if string(raw[1:]) != strings.TrimPrefix(env[1], "FILEES_SVN_PULL_TOKEN=") {
		t.Fatal("token mismatch")
	}
	close(signal)
	deadline := time.Now().Add(time.Second)
	for {
		raw, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if raw[0] == '1' {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cooperative signal missing")
		}
		time.Sleep(time.Millisecond)
	}
	finish()
	if !requested.Load() || forced.Load() || ctx.Err() != nil {
		t.Fatal("cooperative stop killed context")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("private mailbox leaked", err)
	}
}

func TestPullPauseMailboxBoundsBlockedRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	signal := make(chan struct{})
	_, finish, _, forced, err := nativePullMailbox(ctx, signal, cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	close(signal)
	select {
	case <-ctx.Done():
	case <-time.After(4 * time.Second):
		t.Fatal("blocked I/O not interrupted")
	}
	if !forced.Load() {
		t.Fatal("missing own-stop classification")
	}
}

func TestPullPauseAdmissionAndEnvironmentCannotAffectCommit(t *testing.T) {
	signal := make(chan struct{})
	close(signal)
	if _, _, _, _, err := nativePullMailbox(t.Context(), signal, func() {}); !errors.Is(err, ErrPullPaused) {
		t.Fatal(err)
	}
	for _, verb := range []string{"commit", "recover-commit", "cleanup", "status", "propset"} {
		if pullVerb(verb) {
			t.Fatal("mutation/recovery would be killed", verb)
		}
	}
	env := withoutPullEnvironment([]string{"X=1", "filees_svn_pull_pause=bad", "FILEES_SVN_PULL_TOKEN=bad"})
	if len(env) != 1 || env[0] != "X=1" {
		t.Fatal(env)
	}
	if !nativePullCancelled([]byte(`{"ok":false,"errors":[{"code":200015}]}`)) || nativePullCancelled([]byte(`{"ok":false,"errors":[{"code":170013}]}`)) {
		t.Fatal("cancel classification")
	}
}
