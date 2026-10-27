//go:build native_svn_probe && (windows || linux)

package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"filees/internal/svnurl"
	workruntime "filees/pkg/runtime"
)

func TestNativePullPauseBoundsBlockedNetworkRead(t *testing.T) {
	helper := os.Getenv("FILEES_SVN_PROBE")
	if !filepath.IsAbs(helper) {
		t.Fatal("absolute FILEES_SVN_PROBE required")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	pause := &workruntime.SyncPause{}
	ctx, leave, err := pause.EnterPull(t.Context(), "blocked")
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	c := New(Options{NativeSVNPath: helper, Timeout: 20 * time.Second}).(*execClient)
	done := make(chan error, 1)
	go func() {
		_, err := c.Checkout(ctx, "svn://"+listener.Addr().String()+"/fixture", filepath.Join(t.TempDir(), "checkout"))
		done <- err
	}()
	select {
	case conn := <-accepted:
		defer conn.Close() // Intentionally no SVN greeting: real libsvn is blocked in a read.
	case err := <-done:
		t.Fatal("pull did not reach blocked read", err)
	case <-time.After(5 * time.Second):
		t.Fatal("native connection missing")
	}
	if err := pause.SetRepo("blocked", true); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrPullPaused) {
			t.Fatal("own cancellation lost", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("blocked native process was not reaped")
	}
	if ctx.Err() != nil {
		t.Fatal("pause killed parent metadata context")
	}
}

// Real libsvn applies a larger revision while the test watches completed files.
// Stop after at least one file; restart the client/gate, cleanup and reconcile.
// No production WC, SSH server, network fault injector or byte-resume assumption.
func TestNativePullPausePreservesCompletedFilesAndLocalEdit(t *testing.T) {
	helper := os.Getenv("FILEES_SVN_PROBE")
	if !filepath.IsAbs(helper) {
		t.Fatal("absolute FILEES_SVN_PROBE required")
	}
	root := t.TempDir()
	repo, author, reader := filepath.Join(root, "repo"), filepath.Join(root, "author"), filepath.Join(root, "reader")
	if out, err := exec.CommandContext(t.Context(), nativeFixtureTool(t, "svnadmin"), "create", repo).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	url := svnurl.File(repo)
	newClient := func() *execClient {
		return New(Options{NativeSVNPath: helper, SvnPath: filepath.Join(root, "absent-cli"), Timeout: time.Minute}).(*execClient)
	}
	c := newClient()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := c.Checkout(t.Context(), url, author)
	must(err)
	must(os.Mkdir(filepath.Join(author, ".filees"), 0700))
	must(os.WriteFile(filepath.Join(author, "local.txt"), []byte("original"), 0600))
	_, err = c.Add(t.Context(), author, []string{"local.txt"})
	must(err)
	_, rev, err := c.CommitWithRevision(t.Context(), author, url, []string{"local.txt"}, "base", false)
	must(err)
	if rev != 1 {
		t.Fatal(rev)
	}
	_, err = c.Checkout(t.Context(), url, reader)
	must(err)
	must(os.Mkdir(filepath.Join(reader, ".filees"), 0700))
	must(os.WriteFile(filepath.Join(reader, "local.txt"), []byte("unsent local edit"), 0600))
	data := make([]byte, 4<<20)
	_, err = rand.Read(data)
	must(err)
	var paths []string
	for i := range 48 {
		rel := fmt.Sprintf("payload-%03d.bin", i)
		must(os.WriteFile(filepath.Join(author, rel), data, 0600))
		paths = append(paths, rel)
	}
	_, err = c.Add(t.Context(), author, paths)
	must(err)
	_, rev, err = c.CommitWithRevision(t.Context(), author, url, paths, "large incoming revision", false)
	must(err)
	if rev != 2 {
		t.Fatal(rev)
	}
	pauses := &workruntime.SyncPause{}
	store := filepath.Join(root, "pauses.json")
	must(pauses.LoadRepoPauses(store))
	pullCtx, leave, err := pauses.EnterPull(t.Context(), "reader")
	must(err)
	defer leave()
	done := make(chan error, 1)
	go func() { _, err := c.Update(pullCtx, reader); done <- err }()
	first := ""
	deadline := time.Now().Add(15 * time.Second)
	for first == "" {
		select {
		case err := <-done:
			t.Fatalf("update completed before observing active transfer: %v", err)
		default:
		}
		for _, rel := range paths {
			if info, err := os.Stat(filepath.Join(reader, rel)); err == nil && info.Size() == int64(len(data)) {
				first = rel
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no completed file observed")
		}
		time.Sleep(time.Millisecond)
	}
	must(pauses.SetRepo("reader", true))
	select {
	case err := <-done:
		if !errors.Is(err, ErrPullPaused) {
			t.Fatal("missing planned-stop classification", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("active pull failed to stop")
	}
	leave()
	got, err := os.ReadFile(filepath.Join(reader, first))
	must(err)
	if !bytes.Equal(got, data) {
		t.Fatal("completed file lost")
	}
	restarted := &workruntime.SyncPause{}
	must(restarted.LoadRepoPauses(store))
	if _, _, err := restarted.EnterPull(t.Context(), "reader"); !errors.Is(err, workruntime.ErrSyncPaused) {
		t.Fatal("restart resumed without permission", err)
	}
	must(restarted.SetRepo("reader", false))
	ctx, finish, err := restarted.EnterPull(context.Background(), "reader")
	must(err)
	defer finish()
	c = newClient()
	_, err = c.Cleanup(ctx, reader)
	must(err)
	_, err = c.Update(ctx, reader)
	must(err)
	for _, rel := range paths {
		got, err := os.ReadFile(filepath.Join(reader, rel))
		must(err)
		if !bytes.Equal(got, data) {
			t.Fatal("resumed file differs", rel)
		}
	}
	got, err = os.ReadFile(filepath.Join(reader, "local.txt"))
	must(err)
	if string(got) != "unsent local edit" {
		t.Fatal("local edit overwritten")
	}
	if head, err := c.CommitHead(ctx, url); err != nil || head != 2 {
		t.Fatal("pause/resume created revision", head, err)
	}
}
