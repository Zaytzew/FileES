package commit

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestIdleTickSharesTheNativeLeaseRange(t *testing.T) {
	helper := os.Getenv("FILEES_SVN_PROBE")
	if helper == "" {
		t.Skip("set FILEES_SVN_PROBE for native APR interoperability")
	}
	wc := t.TempDir()
	if out, err := exec.CommandContext(t.Context(), "svnadmin", "create", filepath.Join(wc, "repo")).CombinedOutput(); err != nil {
		t.Fatalf("create: %v %s", err, out)
	}
	repo := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(filepath.Join(wc, "repo"))}).String()
	wc = filepath.Join(wc, "copy")
	if out, err := exec.CommandContext(t.Context(), "svn", "checkout", repo, wc).CombinedOutput(); err != nil {
		t.Fatalf("checkout: %v %s", err, out)
	}
	if err := os.Mkdir(filepath.Join(wc, ".filees"), 0700); err != nil {
		t.Fatal(err)
	}
	probe := func() ([]byte, error) {
		return exec.CommandContext(t.Context(), helper, "writer-inspect", "--wc", wc).CombinedOutput()
	}
	if out, err := probe(); err != nil || !emptyIdleWriterRecord(wc) {
		t.Fatalf("clean probe: %v %s", err, out)
	}
	f, err := os.Open(filepath.Join(wc, ".svn", "filees-native-writer-v1"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lock windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &lock); err != nil {
		t.Fatal(err)
	}
	if out, err := probe(); err == nil || !strings.Contains(string(out), "another FileES native writer is active") {
		t.Fatalf("native lease did not overlap: %v %s", err, out)
	}
	if err := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &lock); err != nil {
		t.Fatal(err)
	}
	if out, err := probe(); err != nil {
		t.Fatalf("release: %v %s", err, out)
	}
}

func TestEmptyPublicationTickNeverAuthorizesWork(t *testing.T) {
	for _, mode := range []string{"clean", "first", "expired", "manual", "continuation", "queue", "shout", "held", "pending", "corrupt", "orphan", "live", "missing", "busy", "received"} {
		t.Run(mode, func(t *testing.T) {
			s, base, wc := conflictRecoveryFixture(t)
			in, err := s.readIntent(wc)
			if err != nil {
				t.Fatal(err)
			}
			in.Phase = "done"
			if err := s.writeIntent(wc, in); err != nil {
				t.Fatal(err)
			}
			s.staging = map[string]*stageItem{}
			mkdir := func(path string) {
				t.Helper()
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			write := func(path, data string) {
				t.Helper()
				mkdir(filepath.Dir(path))
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			p := filepath.Join(wc, ".svn", "filees-native-writer-v1")
			if mode != "missing" {
				write(p, "")
			}
			a := &automaticBatchAttempt{}
			ctx := context.WithValue(t.Context(), automaticBatchKey{}, a)
			s.idlePollUntil = time.Now().Add(time.Minute)
			switch mode {
			case "first":
				s.idlePollUntil = time.Time{}
			case "expired":
				s.idlePollUntil = time.Now().Add(-time.Second)
			case "manual":
				ctx = t.Context()
			case "continuation":
				a.continuation = true
			case "queue":
				s.staging["a.txt"] = &stageItem{Rel: "a.txt"}
			case "shout":
				s.shoutComment = "publish"
			case "held":
				s.heldConsecutive = 1
			case "pending":
				in.Phase = "attempting"
				if err := s.writeIntent(wc, in); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				write(transactionPath(wc), "!")
			case "orphan":
				write(p, "filees.native-writer/v1\nforeign\n")
			case "live":
				f, err := os.OpenFile(p, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				var lock windows.Overlapped
				if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &lock); err != nil {
					t.Fatal(err)
				}
			case "busy":
				write(filepath.Join(wc, ".filees", "state", "commit.busy"), "x")
			case "received":
				write(receivedDirectoriesPath(wc), "x")
			}
			// The full path must not act on an unconfirmed writer.
			s.Cli = &writerRecoveryClient{conflictRecoveryClient: base, inspectErr: errors.New("unconfirmed writer")}
			err = s.tryCommitLocked(ctx, wc, false)
			if errors.Is(err, errIdlePublicationTick) != (mode == "clean") || !s.idlePollUntil.IsZero() {
				t.Fatalf("unexpected scheduling decision: %v", err)
			}
			if mode == "clean" {
				err = s.tryCommitLocked(ctx, wc, false)
				if err == nil || errors.Is(err, errIdlePublicationTick) || !s.commitWriterBlocked {
					t.Fatalf("second tick: %v", err)
				}
			}
		})
	}
}

func TestFreshEqualPollCoversOnlyOneAutomaticTick(t *testing.T) {
	s, base, wc := conflictRecoveryFixture(t)
	in, err := s.readIntent(wc)
	if err != nil {
		t.Fatal(err)
	}
	in.Phase = "done"
	if err := s.writeIntent(wc, in); err != nil {
		t.Fatal(err)
	}
	s.staging = map[string]*stageItem{}
	if err := os.MkdirAll(filepath.Join(wc, ".svn"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wc, ".svn", "filees-native-writer-v1"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	c := &writerRecoveryClient{conflictRecoveryClient: base}
	s.Cli = c
	head := filepath.Join(wc, ".filees", "state", "head")
	s.pollOnce(t.Context(), wc, head)
	if s.idlePollUntil.IsZero() {
		t.Fatal("equal poll did not schedule empty tick")
	}
	_, err = s.tryAutomaticBatch(t.Context(), wc, false)
	if !errors.Is(err, errIdlePublicationTick) {
		t.Fatalf("empty tick: %v", err)
	}
	s.pollOnce(t.Context(), wc, head)
	c.inspectErr = errors.New("unconfirmed writer")
	s.pollOnce(t.Context(), wc, head)
	if !s.idlePollUntil.IsZero() || !s.commitWriterBlocked {
		t.Fatal("failed poll reused earlier result")
	}
	_, err = s.tryAutomaticBatch(t.Context(), wc, false)
	if err == nil || errors.Is(err, errIdlePublicationTick) {
		t.Fatalf("failed poll authorized empty tick: %v", err)
	}
}
