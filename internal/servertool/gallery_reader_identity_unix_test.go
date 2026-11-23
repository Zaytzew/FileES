//go:build linux || openbsd

package servertool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

// The second exec is a native Go executable, not a shell script (a
// shebang replaces argv[0] and would conceal a regression on OpenBSD).
const galleryIdentityProbe = "/unused-gallery-identity-probe.json"

func TestMain(m *testing.M) {
	if len(os.Args) == 6 && os.Args[1] == "read-v1" && os.Args[2] == "-config" && os.Args[3] == galleryIdentityProbe {
		exe, e := os.Executable()
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(69)
		}
		if e = json.NewEncoder(os.Stdout).Encode([]string{os.Args[0], exe, os.Getenv("PATH"), os.Getenv("LC_CTYPE")}); e != nil {
			os.Exit(70)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestGalleryReaderExecIdentity(t *testing.T) {
	const helper = "FILEES_TEST_READER_IDENTITY_CHILD"
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	if os.Getenv(helper) == "1" {
		e = execGalleryReader(exe, galleryIdentityProbe, []string{uuid.NewString(), uuid.NewString(), strings.Repeat("a", 64)})
		t.Fatal(e)
	}
	if !filepath.IsAbs(exe) {
		t.Fatal("test binary path is not absolute")
	}
	fd, e := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if e != nil {
		t.Fatal(e)
	}
	peer, child := os.NewFile(uintptr(fd[0]), "peer"), os.NewFile(uintptr(fd[1]), "child")
	defer peer.Close()
	defer child.Close()
	r, w, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	defer w.Close()
	if _, e = w.WriteString(strings.Repeat("a", 64)); e != nil {
		t.Fatal(e)
	}
	w.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestGalleryReaderExecIdentity$")
	cmd.Dir = t.TempDir()
	cmd.Env = []string{helper + "=1"}
	cmd.ExtraFiles = []*os.File{child, r}
	var diag bytes.Buffer
	cmd.Stderr = &diag
	out, e := cmd.Output()
	if e != nil {
		t.Fatalf("reader launch: %v: %s", e, diag.Bytes())
	}
	var got []string
	if e = json.Unmarshal(out, &got); e != nil || len(got) != 4 || got[0] != exe || got[1] != exe || got[2] != "" || got[3] != "C.UTF-8" {
		t.Fatalf("unexpected reader identity/environment: %q (%v)", out, e)
	}
}

// Real reader, real exec pledge, no SSH daemon or media. An absent first
// projection must be an HTTP policy wait, not an exec error or disconnect.
func TestGalleryReaderExecPolicyWait(t *testing.T) {
	const binVar = "FILEES_LAB_GALLERY_READ_V1"
	bin := os.Getenv(binVar)
	if bin == "" {
		t.Skip("set an explicit lab Gallery executable")
	}
	const cfgVar = "FILEES_TEST_GALLERY_EXEC_CONFIG"
	if cfg := os.Getenv(cfgVar); cfg != "" {
		if e := execGalleryReader(bin, cfg, []string{uuid.NewString(), uuid.NewString(), strings.Repeat("b", 64)}); e != nil {
			t.Fatal(e)
		}
	}
	root := t.TempDir()
	cfg := filepath.Join(root, "reader.json")
	raw, e := json.Marshal(map[string]string{"root": root, "view_root": filepath.Join(root, "views"), "svnlook": "/unused/never-run-without-policy"})
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(cfg, raw, 0600); e != nil {
		t.Fatal(e)
	}
	pair := func() (*os.File, *os.File) {
		fd, e := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if e != nil {
			t.Fatal(e)
		}
		a, b := os.NewFile(uintptr(fd[0]), "local"), os.NewFile(uintptr(fd[1]), "child")
		t.Cleanup(func() { a.Close(); b.Close() })
		return a, b
	}
	data, remote := pair()
	_, broker := pair()
	r, w, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	defer w.Close()
	if _, e = w.WriteString(strings.Repeat("b", 64)); e != nil {
		t.Fatal(e)
	}
	w.Close()
	viewer, e := net.FileConn(data)
	if e != nil {
		t.Fatal(e)
	}
	defer viewer.Close()
	data.Close()
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestGalleryReaderExecPolicyWait$")
	cmd.Env = []string{binVar + "=" + bin, cfgVar + "=" + cfg}
	cmd.Dir = root
	cmd.ExtraFiles = []*os.File{broker, r}
	cmd.Stdin, cmd.Stdout = remote, remote
	var diag bytes.Buffer
	cmd.Stderr = &diag
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	remote.Close()
	broker.Close()
	r.Close()
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
		if t.Failed() {
			t.Log(diag.String())
		}
	}()
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	var used atomic.Bool
	tr := http.Transport{Protocols: &protocols, DialContext: func(context.Context, string, string) (net.Conn, error) {
		if used.Swap(true) {
			return nil, errors.New("unexpected second dial")
		}
		return viewer, nil
	}}
	defer tr.CloseIdleConnections()
	req, e := http.NewRequestWithContext(ctx, "GET", "http://gallery.invalid/v1/albums", nil)
	if e != nil {
		t.Fatal(e)
	}
	res, e := tr.RoundTrip(req)
	if e != nil {
		t.Fatal(e)
	}
	body, e := io.ReadAll(io.LimitReader(res.Body, 4096))
	res.Body.Close()
	var msg struct{ Error string }
	if e != nil || json.Unmarshal(body, &msg) != nil || res.ProtoMajor != 2 || res.StatusCode != 503 || msg.Error != "policy_pending" || res.Header.Get("Retry-After") == "" {
		t.Fatalf("unexpected policy response: %s %d %q: %v", res.Proto, res.StatusCode, body, e)
	}
	tr.CloseIdleConnections()
	viewer.Close()
	if e = cmd.Wait(); e != nil {
		t.Fatal(e)
	}
}
