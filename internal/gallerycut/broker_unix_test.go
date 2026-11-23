//go:build openbsd || linux

package gallerycut

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filees/internal/storagewatch"
	"golang.org/x/sys/unix"
)

type peer struct {
	net.Conn
	result chan error
	t      *testing.T
}

func start(t *testing.T, b Broker) peer {
	t.Helper()
	a, s := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- b.Serve(t.Context(), s) }()
	a.SetDeadline(time.Now().Add(5 * time.Second))
	t.Cleanup(func() { a.Close() })
	return peer{a, done, t}
}
func (p peer) get(size int64) reply {
	p.t.Helper()
	if err := json.NewEncoder(p).Encode(map[string]any{"op": "cut_acquire", "id": strings.Repeat("f", 64), "bytes": size}); err != nil {
		p.t.Fatal(err)
	}
	var v reply
	if err := json.NewDecoder(p).Decode(&v); err != nil {
		p.t.Fatal(err)
	}
	return v
}
func lab(t *testing.T) Broker {
	return Broker{RealmID: testRealm, Gate: storagewatch.Gate{Root: t.TempDir()}, CacheDir: t.TempDir(), MaxCut: 3 * time.Second}
}

func TestLostReleaseReplyDoesNotUndoCompletion(t *testing.T) {
	b := lab(t)
	p := start(t, b)
	v := p.get(8)
	if !v.OK {
		t.Fatal(v)
	}
	if err := json.NewEncoder(p).Encode(map[string]any{"op": "cut_release", "lease": v.Lease, "published": 8, "leftover": 0, "leftover_files": 0, "leftover_names": []string{}}); err != nil {
		t.Fatal(err)
	}
	// net.Pipe cannot deliver the ACK: the entire release was consumed,
	// but the peer closes before reading any response bytes.
	p.Close()
	if err := <-p.result; err == nil || errors.Is(err, storagewatch.ErrUnfinishedWriter) {
		t.Fatal(err)
	}
	if err := b.Gate.WithExclusive(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(b.Gate.Root, ".gallery-cut.pending")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestCutAdmissionAndRelease(t *testing.T) {
	b := lab(t)
	p := start(t, b)
	other := start(t, b)
	if v := p.get(math.MaxInt64); v.OK || v.Reason != "capacity" {
		t.Fatal(v)
	}
	v := p.get(12)
	if !v.OK || v.Lease == "" {
		t.Fatal(v)
	}
	if c := other.get(17); c.OK || c.Reason != "unavailable" {
		t.Fatal(c)
	}
	if c := p.get(17); c.OK || c.Reason != "unavailable" {
		t.Fatal(c)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	if err := b.Gate.WithExclusive(ctx, func() error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := json.NewEncoder(p).Encode(map[string]any{"op": "cut_release", "lease": v.Lease, "published": 12, "leftover": 0, "leftover_files": 0, "leftover_names": []string{}}); err != nil {
		t.Fatal(err)
	}
	var ack reply
	if err := json.NewDecoder(p).Decode(&ack); err != nil || ack != (reply{OK: true}) {
		t.Fatal(ack, err)
	}
	// Same connection: no buffered or duplicate reply may satisfy the next call.
	if v := p.get(math.MaxInt64); v.OK || v.Reason != "capacity" {
		t.Fatal(v)
	}
	p.Close()
	if err := <-p.result; err != nil {
		t.Fatal(err)
	}
	if err := b.Gate.WithExclusive(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := b.Gate.Hold(); err != nil {
		t.Fatal(err)
	}
	if v := other.get(12); v.OK || v.Reason != "unavailable" {
		t.Fatal(v)
	}
}

func TestCutLostContact(t *testing.T) {
	for _, mode := range []string{"eof", "wrong-token", "timeout", "confirmed-cleanup", "failed-cleanup"} {
		t.Run(mode, func(t *testing.T) {
			b := lab(t)
			settled := false
			if mode == "timeout" {
				b.MaxCut = 200 * time.Millisecond
			}
			if strings.HasSuffix(mode, "cleanup") {
				b.Settle = func(id string) error {
					settled = true
					if id != strings.Repeat("f", 64) || mode == "failed-cleanup" {
						return errors.New("no proof")
					}
					return nil
				}
			}
			p := start(t, b)
			if v := p.get(42); !v.OK {
				t.Fatal(v)
			}
			if mode == "wrong-token" {
				io.WriteString(p, "{\"op\":\"cut_release\",\"lease\":\"wrong\"}\n")
			}
			if mode != "timeout" {
				p.Close()
			}
			err := <-p.result
			if err == nil || settled != strings.HasSuffix(mode, "cleanup") {
				t.Fatal(err, settled)
			}
			held := mode != "confirmed-cleanup"
			if errors.Is(err, storagewatch.ErrUnfinishedWriter) != held {
				t.Fatal(err)
			}
			_, stat := os.Stat(filepath.Join(b.Gate.Root, ".gallery-cut.pending"))
			if (stat == nil) != held {
				t.Fatal(stat)
			}
			err = b.Gate.WithExclusive(t.Context(), func() error { return nil })
			if held && !errors.Is(err, storagewatch.ErrUnfinishedWriter) || !held && err != nil {
				t.Fatal(err)
			}
			if held {
				other := start(t, b)
				if v := other.get(11); v.OK || v.Reason != "unavailable" {
					t.Fatal(v)
				}
			}
		})
	}
}

func TestCutInvalidFrames(t *testing.T) {
	for _, s := range []string{"{}\n", "{\"op\":\"cut_release\",\"lease\":\"a\",\"lease\":\"b\"}\n", "{\"op\":\"cut_release\",\"lease\":\"a\"} {}\n", "{\"op\":\"cut_release\",\"lease\":\"a\"}", strings.Repeat(" ", 1024) + "\n"} {
		if _, err := read(bufio.NewReaderSize(strings.NewReader(s), 1024)); err == nil {
			t.Fatalf("accepted invalid frame")
		}
	}
}

func TestPrivateDescriptorInstallationStop(t *testing.T) {
	b := lab(t)
	fd, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(n int) net.Conn {
		f := os.NewFile(uintptr(n), "cut-control")
		defer f.Close()
		c, e := net.FileConn(f)
		if e != nil {
			t.Fatal(e)
		}
		return c
	}
	client, server := conn(fd[0]), conn(fd[1])
	defer client.Close()
	done := make(chan error, 1)
	go func() { done <- b.Serve(t.Context(), server) }()
	p := peer{client, done, t}
	client.SetDeadline(time.Now().Add(5 * time.Second))
	binding := storagewatch.InstallationBinding{OperationID: "d1ae6ff5-88e5-4849-a5fc-23185631bb9b", PreviousManifest: strings.Repeat("a", 64), CandidateManifest: strings.Repeat("b", 64)}
	if err := b.Gate.RequestInstallationStop(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	if v := p.get(10); v.OK || v.Reason != "installation_stopped" {
		t.Fatal(v)
	}
	if _, err := os.Stat(filepath.Join(b.Gate.Root, ".gallery-cut.pending")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	client.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCutSupervisorExit(t *testing.T) {
	if root := os.Getenv("FILEES_TEST_GALLERYCUT_ROOT"); root != "" {
		f := os.NewFile(3, "cut")
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		b := Broker{RealmID: testRealm, Gate: storagewatch.Gate{Root: root}, CacheDir: root, MaxCut: time.Minute}
		t.Fatal(b.Serve(t.Context(), c))
		return
	}
	b := lab(t)
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	clientFD, serverFD := os.NewFile(uintptr(pair[0]), "client"), os.NewFile(uintptr(pair[1]), "server")
	unix.CloseOnExec(pair[0])
	unix.CloseOnExec(pair[1])
	defer serverFD.Close()
	client, err := net.FileConn(clientFD)
	clientFD.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCutSupervisorExit$")
	cmd.ExtraFiles = []*os.File{serverFD}
	cmd.Env = append(os.Environ(), "FILEES_TEST_GALLERYCUT_ROOT="+b.Gate.Root)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	serverFD.Close()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	if v := (peer{client, nil, t}).get(10); !v.OK {
		t.Fatal(v)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("expected interrupted supervisor")
	}
	if err := b.Gate.WithExclusive(t.Context(), func() error { return nil }); !errors.Is(err, storagewatch.ErrUnfinishedWriter) {
		t.Fatal(err)
	}
	next := start(t, b)
	if v := next.get(10); v.OK || v.Reason != "unavailable" {
		t.Fatal(v)
	}
}
