package servertool

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"filees/internal/storagewatch"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func TestGalleryNonceChild(t *testing.T) {
	for i, s := range os.Args {
		if s != "--gallery-session-child" {
			continue
		}
		if err := execGalleryReader(os.Args[i-1], "/etc/filees/galeria.json", os.Args[i+1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(69)
		}
	}
}

func TestGallerySSHDispatchGate(t *testing.T) {
	for _, cmd := range []string{"filees gallery-read-v1", "filees gallery-read-v1 extra"} {
		code := runClientEntry("/missing-gallery-test-config", []string{uuid.NewString(), uuid.NewString()}, nil, io.Discard, io.Discard, func(string) string { return cmd }, nil, nil)
		want := ExitUnavailable
		if cmd == "filees gallery-read-v1" && previewGalleryEntry != nil {
			want = ExitConfig
		}
		if code != want {
			t.Fatalf("command %q exit %d want %d", cmd, code, want)
		}
	}
}

func TestGalleryReaderRealRevoke(t *testing.T) {
	testGalleryEnd(t, true)
}

func TestGalleryReaderNormalExitWithDescendant(t *testing.T) {
	testGalleryEnd(t, false)
}

func testGalleryEnd(t *testing.T, revoke bool) {
	// Reap the orphan ourselves instead of relying on the test host's init.
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	defer unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0)
	m, c, g, old := newSupervisorTestSession(t)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "realms", g.RealmID, "playback"), 0700); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(root, "reader")
	const script = `#!/bin/sh
test "$1" = read-v1 && test "$2" = -config && test "$3" = /etc/filees/galeria.json || exit 3
test "$LC_CTYPE" = C.UTF-8 && test -z "$FILEES_TEST_NO_LEAK" && test ! -e /proc/self/fd/4 || exit 4
(trap '' TERM; exec /bin/sleep 60) 3>&- &
printf '%s %s %s %s\n' "$$" "$!" "$4" "$5"
printf '{"op":"cut_acquire","bytes":32,"id":"%064d"}\n' 0 >&3
IFS= read -r reply <&3 || exit 5
printf '%s\n' "$reply"
IFS= read -r action
if test -n "$action"; then
 printf '%s\n' "$action" >&3
 IFS= read -r ack <&3 || exit 6
 printf '%s\n' "$ack"
fi
exit 0
`
	if err := os.WriteFile(fixture, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	c.Activation.ClientEntryPath = filepath.Join(root, "entry")
	if err = os.WriteFile(c.Activation.ClientEntryPath, []byte("#!/bin/sh\nexec "+quote(path)+" -test.run='^TestGalleryNonceChild$' -- "+quote(fixture)+" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FILEES_TEST_NO_LEAK", "must-not-cross")
	bind := galleryReaderBinding{uuid.NewString(), root, time.Minute}
	denied, peer := net.Pipe()
	code, err := superviseGalleryReader(context.Background(), c, m, g.OperationID, g.ClientID, bind, denied, os.Stderr)
	peer.Close()
	if code != ExitUnavailable || err == nil {
		t.Fatalf("foreign realm admitted: %d %v", code, err)
	}
	bind.realm = g.RealmID
	stream, viewer := net.Pipe()
	defer viewer.Close()
	viewer.SetDeadline(time.Now().Add(15 * time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		code, e := superviseGalleryReader(ctx, c, m, g.OperationID, g.ClientID, bind, stream, os.Stderr)
		want := ExitOK
		if revoke {
			want = ExitUnavailable
		}
		if code != want {
			e = fmt.Errorf("unexpected exit %d: %v", code, e)
		}
		done <- e
	}()
	r := bufio.NewReader(viewer)
	line, e := r.ReadString('\n')
	if e != nil {
		t.Fatal("reader readiness:", e)
	}
	fields := strings.Fields(line)
	if len(fields) != 4 || fields[2] != g.ClientID || fields[3] != g.RealmID {
		t.Fatal("incorrect binding", line)
	}
	pids := []int{}
	for _, s := range fields[:2] {
		p, e := strconv.Atoi(s)
		if e != nil || p <= 1 {
			t.Fatal("bad pid")
		}
		pids = append(pids, p)
	}
	line, e = r.ReadString('\n')
	var ack struct {
		OK    bool
		Lease string
	}
	if e != nil || json.Unmarshal([]byte(line), &ack) != nil || !ack.OK || ack.Lease == "" {
		t.Fatal("missing broker admission:", line, e)
	}
	if revoke {
		if _, e = m.Revoke(context.Background(), g.ClientID, "Gallery acceptance"); e != nil {
			t.Fatal(e)
		}
	} else {
		if _, e = fmt.Fprintf(viewer, "{\"op\":\"cut_release\",\"lease\":%q,\"published\":32,\"leftover\":0,\"leftover_files\":0,\"leftover_names\":[]}\n", ack.Lease); e != nil {
			t.Fatal(e)
		}
		if line, e = r.ReadString('\n'); e != nil || strings.TrimSpace(line) != `{"ok":true}` {
			t.Fatal("release ACK:", line, e)
		}
	}
	select {
	case e = <-done:
		if (revoke && !errors.Is(e, storagewatch.ErrUnfinishedWriter)) || (!revoke && e != nil) {
			t.Fatal(e)
		}
	case <-ctx.Done():
		t.Fatal("revocation did not stop session")
	}
	if e = syscall.Kill(pids[0], 0); !errors.Is(e, unix.ESRCH) {
		t.Fatalf("leader not reaped: %v", e)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		var status unix.WaitStatus
		if n, err := unix.Wait4(pids[1], &status, unix.WNOHANG, nil); err == nil && n == pids[1] && (!status.Signaled() || status.Signal() != unix.SIGKILL) {
			t.Fatal("descendant not killed:", status)
		}
		e = syscall.Kill(pids[1], 0)
		if errors.Is(e, unix.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("decoder survived revoke")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if e = syscall.Kill(-pids[0], 0); !errors.Is(e, unix.ESRCH) {
		t.Fatal("process group still exists:", e)
	}
	if _, e = os.Stat(filepath.Join(c.Activation.Root, ".gallery-cut.pending")); (revoke && e != nil) || (!revoke && !errors.Is(e, os.ErrNotExist)) {
		t.Fatal("incorrect cut settlement:", e)
	}
	if _, e = io.ReadAll(viewer); e != nil {
		t.Fatal(e)
	}
}
