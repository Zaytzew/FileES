//go:build windows && !nocfapi

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

func init() { prepareAnchorTreeLane = windowsAnchorTreeLane }

// Go passes only the two child ends via its explicit Windows handle list.
// No address, named endpoint, access to a different root or data reads.
func windowsAnchorTreeLane(command *exec.Cmd, root string) (*anchorTreeLane, func()) {
	noop := func() {}
	childIn, send, err := os.Pipe()
	if err != nil {
		return nil, noop
	}
	recv, childOut, err := os.Pipe()
	if err != nil {
		_ = childIn.Close()
		_ = send.Close()
		return nil, noop
	}
	return bindAnchorTreePipes(command, root, childIn, send, recv, childOut)
}

func bindAnchorTreePipes(command *exec.Cmd, root string, childIn, send, recv, childOut *os.File) (*anchorTreeLane, func()) {
	noop := func() {}
	ends := func() { _ = childIn.Close(); _ = childOut.Close() }
	var once sync.Once
	lane := &anchorTreeLane{}
	lane.close = func() { once.Do(func() { _ = send.Close(); _ = recv.Close() }) }
	for _, f := range []*os.File{send, recv} {
		if syscall.SetHandleInformation(syscall.Handle(f.Fd()), syscall.HANDLE_FLAG_INHERIT, 0) != nil {
			ends()
			lane.close()
			return nil, noop
		}
	}
	for _, f := range []*os.File{childIn, childOut} {
		if syscall.SetHandleInformation(syscall.Handle(f.Fd()), syscall.HANDLE_FLAG_INHERIT, syscall.HANDLE_FLAG_INHERIT) != nil {
			ends()
			lane.close()
			return nil, noop
		}
	}
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.AdditionalInheritedHandles = append(command.SysProcAttr.AdditionalInheritedHandles, syscall.Handle(childIn.Fd()), syscall.Handle(childOut.Fd()))
	command.Args = append(command.Args, "--tree-in", strconv.FormatUint(uint64(childIn.Fd()), 16), "--tree-out", strconv.FormatUint(uint64(childOut.Fd()), 16))
	scan := bufio.NewScanner(recv)
	scan.Buffer(make([]byte, 4096), 1<<20)
	lane.probe = func(ctx context.Context, paths []string) (cfapiAnswer, error) {
		frame, err := anchorTreeFrame(paths)
		if err != nil {
			return cfapiAnswer{}, err
		}
		var v struct {
			Schema string `json:"schema"`
			cfapiAnswer
		}
		// The root slot owns the entire exchange through validation, even if
		// its caller leaves. Only a completed, successful run publishes v.
		_, err = shortAnchorProbes.run(ctx, root, "tree-states", func(ctx context.Context) ([]byte, error) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if lane.broken.Load() {
				return nil, io.ErrClosedPipe
			}
			if _, e := io.WriteString(send, frame); e != nil {
				lane.broken.Store(true)
				return nil, e
			}
			if !scan.Scan() {
				lane.broken.Store(true)
				if scan.Err() != nil {
					return nil, scan.Err()
				}
				return nil, io.ErrUnexpectedEOF
			}
			if json.Unmarshal(scan.Bytes(), &v) != nil || v.Schema != "filees.cfapi/v1" || !v.OK || len(v.States) != len(paths) {
				lane.broken.Store(true)
				return nil, errors.New("incomplete connected tree observation")
			}
			return nil, nil
		})
		if err != nil {
			return cfapiAnswer{}, err
		}
		return v.cfapiAnswer, nil
	}
	return lane, ends
}

func anchorTreeFrame(paths []string) (string, error) {
	if len(paths) == 0 || len(paths) > 64 {
		return "", errors.New("invalid tree observation count")
	}
	for _, p := range paths {
		if (p != "." && !validTreeProbePath(p)) || len(p) >= 4095 || strings.ContainsAny(p, "\x00\t\n\r") {
			return "", errors.New("invalid tree observation path")
		}
	}
	return strconv.Itoa(len(paths)) + "\n" + strings.Join(paths, "\n") + "\n", nil
}

func validTreeProbePath(p string) bool { clean, ok := cleanAnchorIdentity(p); return ok && clean == p }

func (m *anchorManager) observeDirectoryRows(ctx context.Context, b *anchorBridge, root string, paths []string) (cfapiAnswer, error) {
	if b != nil && b.root == root && len(paths) <= 64 {
		if lane := b.treeProbe.Load(); lane != nil && !lane.broken.Load() {
			return lane.probe(ctx, paths)
		}
	}
	return m.call(ctx, strings.Join(paths, "\n")+"\n", "tree-states", "--root", root)
}
