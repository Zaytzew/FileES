//go:build linux || openbsd

package servertool

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"filees/internal/gallerycut"
	"filees/internal/obsandbox"
	"filees/internal/storagewatch"
	"filees/pkg/activation"
	"filees/pkg/serverconfig"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

// All paths and the single admitted realm are supplied by the operator,
// never by the stream. SSH dispatch is confined to explicit preview builds.
type galleryReaderBinding struct {
	realm, galleryRoot string
	maxCut             time.Duration
}

// RunClientGallerySessionChild is an internal process mode, not an SSH
// command. Neither an executable nor a config path is accepted from argv.
var prepareGalleryChild func(config, realm string) error

func RunClientGallerySessionChild(args []string, stderr io.Writer) int {
	if previewGalleryEntry == nil {
		return ExitUnavailable
	}
	config := "/etc/filees/galeria.json"
	if prepareGalleryChild != nil {
		if len(args) != 3 || !galleryUUID(args[0]) || !galleryUUID(args[1]) {
			return ExitUsage
		}
		// Resolve the operator's fixed entry before dropping the state UID.
		// The target may be in a dedicated readable configuration directory;
		// no reader traversal into private /etc/filees is necessary.
		resolved, err := filepath.EvalSymlinks(config)
		if err != nil {
			report(stderr, "Gallery configuration path", err)
			return ExitUnavailable
		}
		config = resolved
		if err := prepareGalleryChild(config, args[1]); err != nil {
			report(stderr, "Gallery reader permissions", err)
			return ExitUnavailable
		}
	}
	err := execGalleryReader("/usr/local/libexec/filees/galeria", config, args)
	report(stderr, "filees-client-entry Gallery child", err)
	return ExitUnavailable
}

func galleryUUID(s string) bool {
	u, e := uuid.Parse(s)
	return e == nil && u != uuid.Nil && u.String() == s
}

// The nonce pipe is fd 4; only the private broker socket survives exec on 3.
func execGalleryReader(binary, config string, args []string) error {
	if len(args) != 3 || !galleryUUID(args[0]) || !galleryUUID(args[1]) || !filepath.IsAbs(binary) || !filepath.IsAbs(config) {
		return errors.New("invalid Gallery reader binding")
	}
	if err := passSessionGateFD(args[2], 4); err != nil {
		return err
	}
	if kind, err := unix.GetsockoptInt(3, unix.SOL_SOCKET, unix.SO_TYPE); err != nil || kind != unix.SOCK_STREAM {
		return errors.New("missing Gallery cut socket")
	}
	if err := sandboxPledgeForExec("stdio proc exec", "stdio rpath wpath cpath fattr flock proc exec prot_exec unveil"); err != nil {
		return err
	}
	// OpenBSD os.Executable resolves argv[0]. With no PATH, the Gallery
	// reader needs its trusted absolute name to launch its own ffjail.
	return syscall.Exec(binary, []string{binary, "read-v1", "-config", config, args[0], args[1]}, []string{"LC_CTYPE=C.UTF-8"})
}

// Owns the bidirectional transport for this session. Close must unblock both
// Read and Write (including a viewer that stops consuming responses).
func superviseGalleryReader(ctx context.Context, c serverconfig.Config, m *activation.Manager, op, client string, bind galleryReaderBinding, stream io.ReadWriteCloser, diagnostic *os.File) (code int, result error) {
	if stream == nil {
		return ExitUnavailable, errors.New("missing Gallery transport")
	}
	defer stream.Close()
	if m == nil || !galleryUUID(op) || !galleryUUID(client) || !galleryUUID(bind.realm) || bind.maxCut <= 0 || !filepath.IsAbs(bind.galleryRoot) || filepath.Clean(bind.galleryRoot) != bind.galleryRoot || bind.galleryRoot == "/" || !filepath.IsAbs(c.Activation.ClientEntryPath) {
		return ExitUnavailable, errors.New("invalid Gallery session configuration")
	}
	l, err := m.ClaimSession(op, client)
	if err != nil {
		return ExitUnavailable, err
	}
	defer func() {
		result = errors.Join(result, l.Close())
		if result != nil && code == ExitOK {
			code = ExitSoftware
		}
	}()
	if l.Metadata.RealmID != bind.realm || l.Metadata.ClientID != client {
		return ExitUnavailable, errors.New("Gallery not enabled for this activation")
	}
	b := gallerycut.Broker{RealmID: l.Metadata.RealmID, CacheDir: filepath.Join(bind.galleryRoot, "realms", bind.realm, "playback"), Gate: storagewatch.Gate{Root: c.Activation.Root}, MaxCut: bind.maxCut}
	nonce, err := sessionNonce()
	if err != nil {
		return ExitSoftware, err
	}
	fd, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return ExitSoftware, err
	}
	parent, child := os.NewFile(uintptr(fd[0]), "gallery-supervisor"), os.NewFile(uintptr(fd[1]), "gallery-reader")
	conn, err := net.FileConn(parent)
	parent.Close()
	defer child.Close()
	if err != nil {
		return ExitSoftware, err
	}
	defer conn.Close()
	gate, w, err := os.Pipe()
	if err != nil {
		return ExitSoftware, err
	}
	defer gate.Close()
	defer w.Close()
	in, iw, err := os.Pipe()
	if err != nil {
		return ExitSoftware, err
	}
	defer in.Close()
	defer iw.Close()
	or, out, err := os.Pipe()
	if err != nil {
		return ExitSoftware, err
	}
	defer or.Close()
	defer out.Close()
	cmd := exec.Command(c.Activation.ClientEntryPath, "--gallery-session-child", client, l.Metadata.RealmID, nonce)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, diagnostic
	cmd.ExtraFiles = []*os.File{child, gate}
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err = cmd.Start(); err != nil {
		return ExitSoftware, err
	}
	child.Close()
	gate.Close()
	in.Close()
	out.Close()
	pid := cmd.Process.Pid
	// Do not reap the leader before the final group signal. Even an exited
	// leader therefore pins its PID/PGID against reuse while we own it.
	defer func() {
		if cmd.ProcessState == nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
	}()
	profile := sessionSupervisorProfile(c, l)
	profile.Paths = append(profile.Paths, capacityGatePaths(c)...)
	profile.Paths = append(profile.Paths, obsandbox.Path{Label: "gallery-playback-observation", Name: b.CacheDir, Perms: "r"})
	if err = sandboxApply(profile); err != nil {
		return ExitSoftware, err
	}
	exit := galleryExitNotice(pid)
	revoked, err := l.Revoked()
	if err != nil || revoked || ctx.Err() != nil || !m.SessionAllowed(op, client) {
		return ExitUnavailable, errors.Join(err, ctx.Err())
	}
	bctx, cancel := context.WithCancel(ctx)
	broker := make(chan error, 1)
	go func() { broker <- b.Serve(bctx, conn) }()
	defer func() {
		cancel()
		if broker != nil {
			result = errors.Join(result, <-broker)
		}
	}()
	if _, err = io.WriteString(w, nonce); err != nil {
		return ExitSoftware, err
	}
	w.Close()
	pumped := make(chan struct{})
	go func() { _, _ = io.Copy(iw, stream); iw.Close(); close(pumped) }()
	flushed := make(chan struct{})
	go func() { _, _ = io.Copy(stream, or); close(flushed) }()
	poll := time.NewTicker(sessionFIFOPoll)
	defer poll.Stop()
	check := time.NewTicker(sessionPollInterval)
	defer check.Stop()
	ended := false
loop:
	for {
		select {
		case err = <-exit:
			ended = err == nil
			break loop
		case err = <-broker:
			broker = nil
			if err != nil {
				break loop
			}
		case <-ctx.Done():
			err = ctx.Err()
			break loop
		case <-poll.C:
			revoked, err = l.Revoked()
			if err != nil || revoked {
				break loop
			}
		case <-check.C:
			if !m.SessionAllowed(op, client) {
				revoked = true
				break loop
			}
		}
	}
	// No blocking write to the SSH peer precedes this signal. Reap only
	// afterwards, including on normal exit with a surviving descendant.
	if e := syscall.Kill(-pid, syscall.SIGKILL); e != nil && !errors.Is(e, syscall.ESRCH) {
		err = errors.Join(err, e)
	}
	waitErr := cmd.Wait()
	// The child may have sent a complete release just before exiting. Let
	// the broker consume through EOF; cancel only if the private fd lingers.
	if ended && broker != nil {
		select {
		case e := <-broker:
			err = errors.Join(err, e)
			broker = nil
		case <-time.After(sessionKillGrace):
			cancel()
		}
	}
	if ended {
		select {
		case <-flushed:
		case <-time.After(sessionKillGrace):
			err = errors.Join(err, errors.New("Gallery output stalled"))
		}
	}
	stream.Close()
	iw.Close()
	or.Close()
	<-pumped
	<-flushed
	if revoked {
		return ExitUnavailable, err
	}
	if err != nil {
		return ExitSoftware, err
	}
	return sessionChildExitCode(waitErr)
}
