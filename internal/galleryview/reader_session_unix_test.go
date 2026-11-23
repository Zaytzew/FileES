//go:build linux || openbsd

package galleryview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"filees/internal/gallerycut"
	"filees/internal/storagewatch"
	"golang.org/x/sys/unix"
)

// Optional interoperability test: real reader, real SVN publisher, no SSH
// listener, no ambient activation or media. The control FD is separate from h2.
func TestOneGalleryReadV1Session(t *testing.T) {
	runLabReader(t, false, true)
}

func TestReadV1ColdPlayback(t *testing.T) {
	t.Run("with-fd3", func(t *testing.T) { runLabReader(t, true, true) })
	t.Run("without-fd3", func(t *testing.T) { runLabReader(t, true, false) })
}

type ackObserver struct {
	net.Conn
	acks chan struct{}
}

func (c ackObserver) Write(p []byte) (int, error) {
	n, e := c.Conn.Write(p)
	if e == nil && string(p) == "{\"ok\":true}\n" {
		c.acks <- struct{}{}
	}
	return n, e
}
func runLabReader(t *testing.T, movie, withFD bool) {
	reader := os.Getenv("FILEES_LAB_GALLERY_READ_V1")
	if reader == "" {
		t.Skip("requires an explicit lab read-v1 executable")
	}
	if !filepath.IsAbs(reader) {
		t.Fatal("reader must be absolute")
	}
	p, serviceURL := labPublisher(t)
	root := t.TempDir()
	p.Source.ContentRoot = filepath.Join(root, "repos")
	cache := filepath.Join(root, "realms", realm, "playback")
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(root, "reader.json")
	raw, err := json.Marshal(map[string]string{"root": root, "view_root": p.ViewRoot, "svnlook": p.Source.Tool})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, raw, 0600); err != nil {
		t.Fatal(err)
	}
	pair := func() (net.Conn, *os.File) {
		t.Helper()
		fds, e := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if e != nil {
			t.Fatal(e)
		}
		f := os.NewFile(uintptr(fds[0]), "local")
		other := os.NewFile(uintptr(fds[1]), "child")
		c, e := net.FileConn(f)
		f.Close()
		if e != nil {
			other.Close()
			t.Fatal(e)
		}
		t.Cleanup(func() { c.Close(); other.Close() })
		return c, other
	}
	client, data := pair()
	ctl, fd3 := pair()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var samples [][]byte
	if movie {
		run := func(bin string, args ...string) {
			t.Helper()
			c := exec.CommandContext(ctx, bin, args...)
			if out, e := c.CombinedOutput(); e != nil {
				t.Fatalf("%s: %v: %s", bin, e, out)
			}
		}
		if err := os.MkdirAll(p.Source.ContentRoot, 0700); err != nil {
			t.Fatal(err)
		}
		content := filepath.Join(p.Source.ContentRoot, repo)
		run("svnadmin", "create", content)
		input := t.TempDir()
		for i := 0; i < 2; i++ {
			// MP4 container signature and distinct transport payloads. This is
			// a byte/range test, not a video decoder benchmark.
			s := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2"), bytes.Repeat([]byte{byte(1 + i)}, 8192)...)
			samples = append(samples, s)
			if e := os.WriteFile(filepath.Join(input, fmt.Sprintf("movie%d.mp4", i)), s, 0600); e != nil {
				t.Fatal(e)
			}
		}
		dest := url.URL{Scheme: "file", Path: content}
		run("svn", "import", "-q", "-m", "isolated samples", input, dest.String())
		if e := p.Rebuild(ctx, realm, 1); e != nil {
			t.Fatal(e)
		}
		run(reader, "index-v1", "-config", cfg, realm, "-repo", repo)
	}
	cmd := exec.CommandContext(ctx, reader, "read-v1", "-config", cfg, change, realm)
	cmd.Env = []string{"LC_CTYPE=C.UTF-8"}
	cmd.Dir = root
	cmd.Stdin = data
	cmd.Stdout = data
	if withFD {
		cmd.ExtraFiles = []*os.File{fd3}
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	data.Close()
	fd3.Close()
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	done := make(chan error, 1)
	broker := gallerycut.Broker{Gate: storagewatch.Gate{Root: p.ActivationRoot}, RealmID: realm, CacheDir: cache, MaxCut: time.Second}
	acks := make(chan struct{}, 4)
	go func() { done <- broker.Serve(ctx, ackObserver{ctl, acks}) }()
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	var dialed atomic.Bool
	tr := http.Transport{Protocols: &protocols, DialContext: func(context.Context, string, string) (net.Conn, error) {
		if !dialed.CompareAndSwap(false, true) {
			return nil, errors.New("unexpected reconnect")
		}
		return client, nil
	}}
	defer tr.CloseIdleConnections()
	var lastEpoch string
	check := func(code int) error {
		req, e := http.NewRequestWithContext(ctx, "GET", "http://gallery.invalid/v1/albums", nil)
		if e != nil {
			return e
		}
		res, e := tr.RoundTrip(req)
		if e != nil {
			return e
		}
		defer res.Body.Close()
		body, e := io.ReadAll(io.LimitReader(res.Body, 4096))
		if e != nil {
			return e
		}
		if res.ProtoMajor != 2 || res.StatusCode != code {
			return fmt.Errorf("wanted h2/%d, got %s/%d: %q", code, res.Proto, res.StatusCode, body)
		}
		var out struct {
			Epoch string
			Count *int
			Error string
		}
		if e = json.Unmarshal(body, &out); e != nil {
			return e
		}
		if code == 503 && (out.Error != "policy_pending" || res.Header.Get("Retry-After") == "") {
			return fmt.Errorf("not a policy wait: %s", body)
		}
		if code == 200 {
			if out.Count == nil || *out.Count != 0 || out.Epoch == "" || out.Epoch == lastEpoch {
				return fmt.Errorf("missing/unchanged epoch or wrong album count: %s", body)
			}
			lastEpoch = out.Epoch
		}
		return nil
	}
	if movie {
		for _, s := range samples {
			req, e := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://gallery.invalid/v1/original/%x", sha256.Sum256(s)), nil)
			if e != nil {
				t.Fatal(e)
			}
			req.Header.Set("Range", "bytes=8-31")
			res, e := tr.RoundTrip(req)
			if e != nil {
				t.Fatal(e)
			}
			body, e := io.ReadAll(io.LimitReader(res.Body, 16384))
			res.Body.Close()
			if e != nil {
				t.Fatal(e)
			}
			if !withFD {
				list, e := os.ReadDir(cache)
				if res.StatusCode != 503 || res.Header.Get("Retry-After") == "" || e != nil || len(list) != 0 {
					t.Fatalf("no broker: status %d, cache %v, %v: %q", res.StatusCode, list, e, body)
				}
				continue
			}
			if res.StatusCode != 206 || !bytes.Equal(body, s[8:32]) {
				t.Fatalf("range %d: %q", res.StatusCode, body)
			}
			select {
			case <-acks:
			case <-ctx.Done():
				t.Fatal("missing release ACK", ctx.Err())
			}
			stored, e := os.ReadFile(filepath.Join(cache, fmt.Sprintf("%x.orig", sha256.Sum256(s))))
			if e != nil || !bytes.Equal(stored, s) {
				t.Fatal("incomplete playback file", e)
			}
		}
	} else {
		if err := check(503); err != nil {
			t.Fatal(err)
		}
		if err := p.Rebuild(ctx, realm, 1); err != nil {
			t.Fatal(err)
		}
		if err := check(200); err != nil {
			t.Fatal(err)
		}
		if err := p.Change(ctx, realm, func() error {
			if err := check(503); err != nil {
				return err
			}
			return exec.CommandContext(ctx, "svn", "delete", "-q", "-m", "fixture: withdraw gallery declaration", serviceURL+"/admin/gallery").Run()
		}); err != nil {
			t.Fatal(err)
		}
		if err := check(503); err != nil {
			t.Fatal(err)
		}
		if err := p.Rebuild(ctx, realm, 2); err != nil {
			t.Fatal(err)
		}
		if err := check(200); err != nil {
			t.Fatal(err)
		}
	}
	tr.CloseIdleConnections()
	client.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("read-v1 exit: %v (%s)", err, stderr.String())
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
