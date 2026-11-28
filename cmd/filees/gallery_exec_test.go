package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filees/pkg/clientprofile"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcclient"
	"filees/pkg/ipcserver"
	"golang.org/x/crypto/ssh"
)

const probeEnv = "FILEES_TEST_GALLERY_Z3"

func TestGalleryProcessHelper(t *testing.T) {
	switch os.Getenv(probeEnv) {
	case "bridge":
		os.Exit(galleryExecMain([]string{"-server", "lab", "-contract", galleryReader}, os.Stdin, os.Stdout, os.Stderr))
	case "parent":
		c := exec.Command(os.Args[0], "-test.run=^TestGalleryProcessHelper$")
		c.Env = append(os.Environ(), probeEnv+"=bridge")
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := c.Run(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func TestGalleryReaderProcess(t *testing.T) {
	for _, mode := range []string{"exit", "eof", "parent"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 13*time.Second)
			defer cancel()
			dir := t.TempDir()
			rt, err := os.MkdirTemp("", "g3-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(filepath.Join(rt, "ipc")); _ = os.Remove(rt) })
			t.Setenv("XDG_RUNTIME_DIR", filepath.Join(rt, "ipc"))
			t.Setenv("XDG_DATA_HOME", dir)
			s := ipcserver.New(ipcclient.DefaultSocketPath())
			s.SetGalleryExecutable(galleryExecutable())
			const id = "11111111-1111-4111-8111-111111111111"
			s.RegisterActivation(contract.ActivationStatus{ServerID: "lab", RealmID: "realm", ClientID: id, ViewSyncedAt: "now"})
			s.BeginGalleryWatch(ctx, "lab")(id, "realm", "supported", []string{galleryReader}, nil)
			if err := s.Start(ctx); err != nil {
				t.Fatal(err)
			}
			hello, err := ipcclient.New(ipcclient.DefaultSocketPath(), "test").Hello(ctx)
			if err != nil || !slices.Contains(hello.Capabilities, contract.CapGalleryExec) {
				t.Fatal(hello, err)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			port := ln.Addr().(*net.TCPAddr).Port
			makeKey := func() (ed25519.PrivateKey, ssh.Signer) {
				_, p, err := ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				k, err := ssh.NewSignerFromKey(p)
				if err != nil {
					t.Fatal(err)
				}
				return p, k
			}
			private, clientKey := makeKey()
			_, host := makeKey()
			block, err := ssh.MarshalPrivateKey(private, "")
			if err != nil {
				t.Fatal(err)
			}
			keyPath, pinPath := filepath.Join(dir, "identity"), filepath.Join(dir, "known_hosts")
			if err = os.WriteFile(keyPath, pem.EncodeToMemory(block), 0600); err != nil {
				t.Fatal(err)
			}
			pin := fmt.Sprintf("[127.0.0.1]:%d %s", port, ssh.MarshalAuthorizedKey(host.PublicKey()))
			if err = os.WriteFile(pinPath, []byte(pin), 0600); err != nil {
				t.Fatal(err)
			}
			p := clientprofile.Profile{Schema: clientprofile.Schema, ServerID: "lab", ClientID: id, Address: "127.0.0.1", SSHPort: port, IdentityFile: keyPath, KnownHosts: pinPath, ServiceURL: "svn+ssh://example.invalid/", ServiceWC: dir, CachePath: dir, RelativeViewPath: "view.json", PollInterval: time.Minute}
			if err = clientprofile.Store(filepath.Join(clientprofile.DefaultRoot(), "lab", "client-profile.json"), p); err != nil {
				t.Fatal(err)
			}
			if _, err = galleryProfile(clientprofile.DefaultRoot(), contract.GalleryServer{ServerID: "lab", ClientID: "replaced"}); err == nil {
				t.Fatal("accepted mismatched profile")
			}
			request := []byte{0, 255, 1, '\r', '\n', 7}
			config := &ssh.ServerConfig{PublicKeyCallback: func(m ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
				if m.User() != "_filees-client" || !bytes.Equal(k.Marshal(), clientKey.PublicKey().Marshal()) {
					return nil, errors.New("wrong identity")
				}
				return nil, nil
			}}
			config.AddHostKey(host)
			seen := make(chan struct{})
			done := make(chan error, 1)
			go func() { done <- galleryTestPeer(ln, config, request, mode, seen) }()
			sub := "bridge"
			if mode == "parent" {
				sub = "parent"
			}
			c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGalleryProcessHelper$")
			c.Env = append(os.Environ(), probeEnv+"="+sub)
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			c.Stdin = r
			var out, diag bytes.Buffer
			c.Stdout, c.Stderr = &out, &diag
			c.WaitDelay = 4 * time.Second
			if err = c.Start(); err != nil {
				t.Fatal(err)
			}
			defer c.Process.Kill()
			_ = r.Close()
			if _, err = w.Write(request); err != nil {
				t.Fatal(err)
			}
			select {
			case <-seen:
			case err := <-done:
				if err != nil || mode != "exit" {
					t.Fatalf("reader: %v", err)
				}
				done <- nil // a fast peer may complete before this select runs
			case <-ctx.Done():
				_ = c.Wait()
				t.Fatalf("reader not reached: %s", diag.String())
			}
			if mode == "parent" {
				if err := c.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			} else if mode == "eof" {
				_ = w.Close()
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("SSH survived")
			}
			err = c.Wait()
			if mode == "exit" && (c.ProcessState.ExitCode() != 75 || !bytes.Equal(out.Bytes(), request) || diag.Len() != 0) {
				t.Fatalf("code %v, stdout %x, stderr %q", err, out.Bytes(), diag.String())
			}
			if mode == "eof" && c.ProcessState.ExitCode() != 255 {
				t.Fatalf("EOF code %v", err)
			}
		})
	}
}

func galleryTestPeer(ln net.Listener, cfg *ssh.ServerConfig, data []byte, mode string, seen chan struct{}) error {
	raw, err := ln.Accept()
	if err != nil {
		return err
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(8 * time.Second))
	conn, chs, reqs, err := ssh.NewServerConn(raw, cfg)
	if err != nil {
		return err
	}
	defer conn.Close()
	go ssh.DiscardRequests(reqs)
	ch, ok := <-chs
	if !ok || ch.ChannelType() != "session" {
		return errors.New("no session")
	}
	stream, requests, err := ch.Accept()
	if err != nil {
		return err
	}
	q, ok := <-requests
	var p struct{ Command string }
	if !ok || q.Type != "exec" || ssh.Unmarshal(q.Payload, &p) != nil || p.Command != "filees gallery-read-v1" {
		return errors.New("wrong command")
	}
	if err = q.Reply(true, nil); err != nil {
		return err
	}
	buf := make([]byte, len(data))
	if _, err = io.ReadFull(stream, buf); err != nil || !bytes.Equal(buf, data) {
		return fmt.Errorf("payload %x: %v", buf, err)
	}
	close(seen)
	if mode == "exit" {
		if _, err = stream.Write(data); err != nil {
			return err
		}
		_, err = stream.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{75}))
		return errors.Join(err, stream.Close())
	}
	// Ignore channel EOF. Require a transport disconnect, not a fixture timeout.
	start := time.Now()
	err = conn.Wait()
	if time.Since(start) > 6*time.Second {
		return fmt.Errorf("late disconnect: %v", err)
	}
	return nil
}

func TestGalleryAdmission(t *testing.T) {
	for _, tc := range []struct {
		state, client, reader, key string
		detached                   bool
	}{
		{"supported", "active", galleryReader, "", false}, {"supported", "", galleryReader, "gallery.reader_unavailable", false},
		{"unavailable", "active", galleryReader, "gallery.reader_unavailable", false}, {"unsupported", "active", galleryReader, "gallery.reader_unsupported", false},
		{"supported", "active", "other", "gallery.reader_unsupported", false}, {"supported", "active", galleryReader, "gallery.profile_inactive", true},
	} {
		e := contract.GalleryServer{ServerID: "lab", Gallery: tc.state, ClientID: tc.client, Reader: []string{tc.reader}, Detached: tc.detached}
		v := contract.GalleryContextResult{Exec: "local", Servers: []contract.GalleryServer{e}}
		if _, key := galleryGrant(v, "lab"); string(key) != tc.key {
			t.Fatalf("%v: %s", tc, key)
		}
		if _, key := galleryGrant(v, "missing"); key != "gallery.server_unknown" {
			t.Fatal(key)
		}
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	for _, tc := range []struct {
		args []string
		key  string
	}{
		{[]string{"-server", "lab", "-contract", galleryReader}, "gallery.daemon_unavailable"},
		{[]string{"-server", "lab", "-contract", "other"}, "gallery.contract_unsupported"},
		{[]string{"-server", "lab", "-contract", galleryReader, "-realm", "other"}, "gallery.contract_unsupported"},
	} {
		var out, diag bytes.Buffer
		if code := galleryExecMain(tc.args, strings.NewReader(""), &out, &diag); code == 0 || out.Len() != 0 || !strings.Contains(diag.String(), tc.key) {
			t.Fatalf("%v: %d %q %q", tc.args, code, out.String(), diag.String())
		}
	}
}
