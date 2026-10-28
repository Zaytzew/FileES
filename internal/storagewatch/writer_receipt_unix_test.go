//go:build linux || openbsd

package storagewatch

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestWriterReceiptRejectsAliasesAndPermissions(t *testing.T) {
	for _, kind := range []string{"hardlink", "symlink", "public"} {
		t.Run(kind, func(t *testing.T) {
			g := Gate{Root: t.TempDir()}
			w := completedReceipt(t, g)
			switch kind {
			case "hardlink":
				if err := os.Link(w.path, filepath.Join(g.Root, "extra-link")); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				dest := filepath.Join(g.Root, "saved")
				if err := os.Rename(w.path, dest); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(dest, w.path); err != nil {
					t.Fatal(err)
				}
			case "public":
				if err := os.Chmod(w.path, 0644); err != nil {
					t.Fatal(err)
				}
			}
			entered := false
			err := g.WithExclusive(t.Context(), func() error { entered = true; return nil })
			if !errors.Is(err, ErrUnfinishedWriter) || entered {
				t.Fatal(err, entered)
			}
		})
	}
}

func TestWriterReceiptExclusiveStillWaitsForLease(t *testing.T) {
	g := Gate{Root: t.TempDir()}
	ready, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- g.withLock(t.Context(), false, func() error {
			w, err := g.beginWriter()
			if err != nil {
				return err
			}
			defer w.file.Close()
			if err := w.acknowledge(); err != nil {
				return err
			}
			close(ready)
			<-release
			return nil // simulate completed work whose path cleanup failed
		})
	}()
	<-ready
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := g.WithExclusive(ctx, func() error { t.Error("entered while writer owns lease"); return nil })
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := g.WithExclusive(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestWriterReceiptDoesNotMaskBusinessFailure(t *testing.T) {
	g := Gate{Root: t.TempDir()}
	failure := errors.New("business operation failed")
	err := g.WithWriter(t.Context(), func() error { return failure })
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if err := g.WithExclusive(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestWriterReceiptKilledAfterACKRecovers(t *testing.T) {
	if root := os.Getenv("FILEES_TEST_ACK_KILL_ROOT"); root != "" {
		g := Gate{Root: root}
		err := g.withLock(t.Context(), false, func() error {
			w, err := g.beginWriter()
			if err != nil {
				return err
			}
			defer w.file.Close()
			if err := w.acknowledge(); err != nil {
				return err
			}
			if _, err := os.Stdout.WriteString("ready"); err != nil {
				return err
			}
			_, err = io.Copy(io.Discard, os.Stdin)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	g := Gate{Root: t.TempDir()}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWriterReceiptKilledAfterACKRecovers$")
	cmd.Env = append(os.Environ(), "FILEES_TEST_ACK_KILL_ROOT="+g.Root)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	var ready [5]byte
	if _, err := io.ReadFull(stdout, ready[:]); err != nil || string(ready[:]) != "ready" {
		t.Fatal(string(ready[:]), err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("child was not killed")
	}
	if err := g.WithExclusive(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}
