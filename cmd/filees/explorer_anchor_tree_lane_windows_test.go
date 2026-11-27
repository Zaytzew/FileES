//go:build windows && !nocfapi

package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestTreeLaneLateReplyCannotSatisfyAnotherTurn(t *testing.T) {
	in, send, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	recv, out, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	lane, ends := bindAnchorTreePipes(&exec.Cmd{}, root, in, send, recv, out)
	if lane == nil {
		t.Fatal("no lane")
	}
	defer lane.close()
	defer ends()
	started, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	go func() {
		reader := bufio.NewScanner(in)
		for i := 0; i < 2; i++ {
			if !reader.Scan() || reader.Text() != "1" || !reader.Scan() {
				return
			}
			name := reader.Text()
			if i == 0 {
				close(started)
				<-release
			}
			_, _ = io.WriteString(out, "{\"schema\":\"filees.cfapi/v1\",\"ok\":true,\"states\":[{\"ok\":true,\"identity\":\""+name+"\"}]}\n")
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() { _, e := lane.probe(ctx, []string{"first"}); finished <- e }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first request not sent")
	}
	cancel()
	if e := <-finished; !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	turn, end := context.WithTimeout(t.Context(), 30*time.Millisecond)
	if _, e := lane.probe(turn, []string{"not-sent"}); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(e)
	}
	end()
	close(release)
	next, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	a, e := lane.probe(next, []string{"second"})
	if e != nil || len(a.States) != 1 || a.States[0].Identity != "second" {
		t.Fatal(a, e)
	}
}

func TestTreeLaneFrameBounds(t *testing.T) {
	for _, p := range [][]string{nil, make([]string, 65), {"a\nb"}, {"../x"}, {".filees/x"}, {"/x"}, {"a\\b"}, {strings.Repeat("x", 4095)}} {
		if _, e := anchorTreeFrame(p); e == nil {
			t.Fatal("invalid frame accepted", len(p))
		}
	}
	if s, e := anchorTreeFrame([]string{".", "p/a"}); e != nil || s != "2\n.\np/a\n" {
		t.Fatal(s, e)
	}
}
