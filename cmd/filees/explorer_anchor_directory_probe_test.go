//go:build windows && native_cfapi_probe && !nocfapi

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// Matched warm runs: process CPU (not just elapsed time) for starting the
// exact same verb, then for the same start plus a real 16-row NTFS probe.
func TestAnchorTreeProcessCost(t *testing.T) {
	root := t.TempDir()
	p := newLocalStateProbe(t, root, "", "f\t4096\tremote.bin\tremote.bin\n")
	const rounds = 24
	var cpu, wall [2]time.Duration
	for i := 0; i < rounds; i++ {
		for j := 0; j < 2; j++ {
			k := (i + j) % 2
			cmd := exec.CommandContext(t.Context(), p.helper, "tree-states", "--root", root)
			cmd.Stdin = strings.NewReader(strings.Repeat("remote.bin\n", 16*k))
			start := time.Now()
			raw, err := cmd.Output()
			wall[k] += time.Since(start)
			var a cfapiAnswer
			if err != nil || json.Unmarshal(raw, &a) != nil || !a.OK || len(a.States) != 16*k {
				t.Fatal(err, string(raw))
			}
			for _, s := range a.States {
				if !s.OK || !s.Partial || s.Identity != "remote.bin" {
					t.Fatal(s)
				}
			}
			cpu[k] += cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
		}
	}
	t.Logf("mean (n=%d each), empty: cpu=%v wall=%v; 16 rows: cpu=%v wall=%v", rounds, cpu[0]/rounds, wall[0]/rounds, cpu[1]/rounds, wall[1]/rounds)
}

func TestAnchorTreeConnectedReadAndBlockedProbe(t *testing.T) {
	root := t.TempDir()
	var seed strings.Builder
	paths := []string{".", "absent"}
	for i := 0; i < 14; i++ {
		p := fmt.Sprintf("test-%d.bin", i)
		fmt.Fprintf(&seed, "f\t4096\t%s\t%s\n", p, p)
		paths = append(paths, p)
	}
	p := newLocalStateProbe(t, root, "", seed.String())
	p.stop()
	data := strings.Repeat("A", 4096)
	source := filepath.Join(t.TempDir(), "source")
	if e := os.WriteFile(source, []byte(data), 0600); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var send, recv *os.File
	prepare := func(cmd *exec.Cmd, root string) (*anchorTreeLane, func()) {
		in, w, e := os.Pipe()
		if e != nil {
			t.Fatal(e)
		}
		r, out, e := os.Pipe()
		if e != nil {
			t.Fatal(e)
		}
		send, recv = w, r
		return bindAnchorTreePipes(cmd, root, in, w, r, out)
	}
	streams, err := startAnchorWithTreeLane(ctx, p.helper, root, prepare)
	if err != nil {
		t.Fatal(err)
	}
	ready, done := make(chan struct{}), make(chan struct{})
	bridge := &anchorBridge{root: root, retainLocal: true, onConnected: func(context.Context) { close(ready) },
		materialize: func(ctx context.Context, id string) (string, int64, error) {
			if id != paths[2] {
				return "", 0, errors.New("unexpected hydration")
			}
			return source, 1, nil
		},
		readyToAdopt: func(context.Context, string, *int64) (bool, error) { return false, nil }}
	go func() { defer close(done); _ = bridge.serve(ctx, streams) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			streams.abort()
			t.Error("provider did not drain")
		}
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("connect timed out")
	}
	if bridge.treeProbe.Load() == nil {
		t.Fatal("missing negotiated metadata lane")
	}
	m := &anchorManager{helper: p.helper}
	h, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, streams.providerPID)
	if e != nil {
		t.Fatal(e)
	}
	defer windows.CloseHandle(h)
	cpu := func() time.Duration {
		var c, x, k, u windows.Filetime
		if e := windows.GetProcessTimes(h, &c, &x, &k, &u); e != nil {
			t.Fatal(e)
		}
		return time.Duration(uint64(k.HighDateTime)<<32|uint64(k.LowDateTime))*100 +
			time.Duration(uint64(u.HighDateTime)<<32|uint64(u.LowDateTime))*100
	}
	const rounds = 24
	var cold, hot, childCPU, providerCPU time.Duration
	for i := 0; i < rounds; i++ {
		var a, b cfapiAnswer
		one := func() {
			cmd := exec.CommandContext(ctx, p.helper, "tree-states", "--root", root)
			cmd.Stdin = strings.NewReader(strings.Join(paths, "\n") + "\n")
			s := time.Now()
			raw, e := cmd.Output()
			cold += time.Since(s)
			if e != nil || json.Unmarshal(raw, &a) != nil || !a.OK {
				t.Fatal(e, string(raw))
			}
			childCPU += cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
		}
		live := func() {
			start := time.Now()
			c := cpu()
			var e error
			b, e = m.observeDirectoryRows(ctx, bridge, root, paths)
			providerCPU += cpu() - c
			hot += time.Since(start)
			if e != nil {
				t.Fatal(e)
			}
		}
		if i%2 == 0 {
			one()
			live()
		} else {
			live()
			one()
		}
		if !reflect.DeepEqual(a.States, b.States) || len(b.States) != 16 || !b.States[0].Directory || b.States[1].OK || !b.States[2].Partial || b.States[2].Identity != paths[2] {
			t.Fatal("metadata mismatch", b)
		}
	}
	t.Logf("%d matched rounds, 16 rows: one-shot wall=%v CPU=%v; connected wall=%v CPU=%v", rounds, cold/rounds, childCPU/rounds, hot/rounds, providerCPU/rounds)
	// Hold an incomplete metadata frame open. A provider which shares its
	// callback reader with this lane will not deliver the cold file's bytes.
	if _, err = io.WriteString(send, "2\n.\n"); err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	start := time.Now()
	go func() {
		b, e := os.ReadFile(filepath.Join(root, paths[2]))
		if e == nil && string(b) != data {
			e = errors.New("incorrect placeholder bytes")
		}
		read <- e
	}()
	select {
	case e := <-read:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cold open stalled behind observation")
	}
	t.Logf("cold open with metadata frame held: %v", time.Since(start))
	if _, err = io.WriteString(send, "absent\n"); err != nil {
		t.Fatal(err)
	}
	response := bufio.NewReader(recv)
	line, err := response.ReadBytes('\n')
	var a cfapiAnswer
	if err != nil || json.Unmarshal(line, &a) != nil || !a.OK || len(a.States) != 2 || a.States[1].OK {
		t.Fatal("wrong resumed frame", err)
	}
	if _, err = io.WriteString(send, "65\n"); err != nil {
		t.Fatal(err)
	}
	if _, e = response.ReadByte(); e != io.EOF && !errors.Is(e, windows.ERROR_BROKEN_PIPE) {
		t.Fatal("bad frame must close only metadata", e)
	}
	if _, e = m.observeDirectoryRows(ctx, bridge, root, paths); e == nil {
		t.Fatal("dead channel accepted evidence")
	}
	a, err = m.observeDirectoryRows(ctx, bridge, root, paths)
	if err != nil || !a.OK || len(a.States) != 16 {
		t.Fatal("next turn fallback", err)
	}
}

func TestAnchorDirectoryNativeSiblingProbe(t *testing.T) {
	root := t.TempDir()
	helper := probeTool(t, "FILEES_CFAPI")
	m := &anchorManager{helper: helper}
	var seed strings.Builder
	var groups [][]string
	for i := 0; i < 4; i++ {
		d := fmt.Sprintf("sibling-%d", i)
		fmt.Fprintf(&seed, "d\t0\t%s\t%s\n", d, d)
		groups = append(groups, []string{d, d + "/a.bin", d + "/b.bin", d + "/z-absent"})
	}
	prob := newLocalStateProbeWithSetup(t, root, "", seed.String(), func(m *anchorManager) {
		for _, g := range groups {
			listing := "f\t1024\t" + g[1] + "\ta.bin\nf\t2048\t" + g[2] + "\tb.bin\n"
			ans, err := m.call(t.Context(), listing, "placeholders", "--root", filepath.Join(root, g[0]))
			if err != nil || !ans.OK {
				t.Fatal(err, ans)
			}
		}
	})
	read := func(paths []string) []cfapiAnswer {
		t.Helper()
		a, err := m.call(t.Context(), strings.Join(paths, "\n")+"\n", "tree-states", "--root", root)
		if err != nil || !a.OK || len(a.States) != len(paths) {
			t.Fatal(err, a)
		}
		return a.States
	}
	var paths []string
	var dirs []string
	var sorted []anchorRemoteNode
	for _, g := range groups {
		dirs = append(dirs, g[0])
		for _, child := range g[1:] {
			var n anchorRemoteNode
			n.Path = child
			n.Kind = "file"
			n.Identity = child
			sorted = append(sorted, n)
		}
	}
	paths = anchorDirectoryProbePaths(sorted, dirs, sorted[:3], false)
	if len(paths) != 16 {
		t.Fatal("unexpected plan", paths)
	}
	var single, batch time.Duration
	for k := 0; k < 6; k++ {
		var x, y []cfapiAnswer
		one := func() {
			start := time.Now()
			for _, g := range groups {
				x = append(x, read(g)...)
			}
			single += time.Since(start)
		}
		many := func() { start := time.Now(); y = read(paths); batch += time.Since(start) }
		if k%2 == 0 {
			one()
			many()
		} else {
			many()
			one()
		}
		if !reflect.DeepEqual(x, y) {
			t.Fatal("combined and separate metadata differ")
		}
		for i, row := range y {
			switch i % 4 {
			case 0:
				if !row.OK || !row.Directory || row.Identity != paths[i] {
					t.Fatal("directory", i, row)
				}
			case 1, 2:
				if !row.OK || !row.Partial || !row.Placeholder || row.Directory || row.Identity != paths[i] {
					t.Fatal("file", i, row)
				}
			case 3:
				if row.OK || row.HResult == "" {
					t.Fatal("missing row accepted", i, row)
				}
			}
		}
	}
	select {
	case <-prob.fetch:
		t.Fatal("unexpected hydration")
	default:
	}
	t.Logf("native reads: 6 rounds, 4 siblings, 16 rows (4 absent); separate 24 starts %v, combined 6 starts %v", single, batch)
}

func TestAnchorDirectoryNativeMalformedFrameDisconnects(t *testing.T) {
	for _, frame := range []string{
		"directory-set\tprobe\tfolder\t1\tfolder\t1\t4294967296\n",
		"directory-set\tprobe\tfolder\t1\n",
		"directory-set\tprobe\tfolder\t1\tfolder\t1\t1\nunterminated child",
	} {
		t.Run(fmt.Sprintf("frame-%d", len(frame)), func(t *testing.T) {
			root := t.TempDir()
			p := newLocalStateProbe(t, root, "", "d\t0\tfolder\tfolder\n")
			p.stop()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, p.helper, "connect", "--root", root)
			input, err := command.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			output, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewScanner(output)
			if !reader.Scan() || !strings.Contains(reader.Text(), `"ok":true`) {
				t.Fatal("provider not connected")
			}
			_, _ = io.WriteString(input, frame)
			_ = input.Close()
			for reader.Scan() {
				if strings.HasPrefix(reader.Text(), "directory-set\t") {
					t.Fatal("malformed frame acknowledged")
				}
			}
			if err := command.Wait(); err == nil || ctx.Err() != nil {
				t.Fatal("malformed frame did not disconnect promptly", err, ctx.Err())
			}
			// A fresh provider can connect immediately; the bad reader did not
			// leave a registered connection or partially executing command.
			restart := exec.CommandContext(ctx, p.helper, "connect", "--root", root)
			restart.Stdin = strings.NewReader("")
			if out, err := restart.CombinedOutput(); err != nil || !strings.Contains(string(out), `"ok":true`) {
				t.Fatal("reconnect", string(out), err)
			}
		})
	}
}

// Real Cloud Filter metadata, not a filesystem substitute. No owner WC.
func TestAnchorDirectoryNativeBoundedLargeProof(t *testing.T) {
	const count = anchorDirectoryObjectLimit
	root := t.TempDir()
	var listing, paths strings.Builder
	paths.WriteString(".\n")
	for i := range count {
		rel := fmt.Sprintf("file-%04d.bin", i)
		fmt.Fprintf(&listing, "f\t8192\t%s\t%s\n", rel, rel)
		fmt.Fprintln(&paths, rel)
	}
	// Seed before connecting, as for the initial tree in the real provider.
	p := newLocalStateProbe(t, root, "", listing.String())
	m := &anchorManager{helper: p.helper}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	started := time.Now()
	a, err := m.call(ctx, paths.String(), "tree-states", "--root", root)
	cancel()
	if err != nil || !a.OK || len(a.States) != count+1 {
		t.Fatal("bounded large observation", len(a.States), err)
	}
	t.Log("attribute observation", count, time.Since(started))
	var payload strings.Builder
	for i := range count {
		s := a.States[i+1]
		if !s.OK || !s.Placeholder || !s.Partial || !s.InSync || s.Modified != 0 {
			t.Fatal("unproven remote child", i, s)
		}
		fmt.Fprintf(&payload, "file-%04d.bin\t%s\t%s\n", i, s.USN, s.Identity)
	}
	parent := a.States[0]
	started = time.Now()
	p.write(fmt.Sprintf("directory-set\tlarge\t.\t%s\t%s\t1\t%d\n%s", parent.USN, parent.Identity, count, payload.String()))
	select {
	case reply := <-p.reply:
		if reply[2] != hresultOK {
			t.Fatal("large proof", reply)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("large proof exceeded writer budget")
	}
	t.Log("connected parent proof", count, time.Since(started))
	// A sync root need not expose placeholder InSync; the connected ACK
	// still verifies its entire tree without converting or pinning it.
	select {
	case request := <-p.fetch:
		t.Fatal("large proof hydrated content", request)
	default:
	}
	// The one extra row is refused before any filesystem read/mutation.
	if a, err := m.call(t.Context(), paths.String()+".\n", "tree-states", "--root", root); err == nil && a.OK {
		t.Fatal("unbounded metadata request admitted")
	}
}

func TestAnchorDirectoryNativeCAS(t *testing.T) {
	root := t.TempDir()
	p := newLocalStateProbe(t, root, "", "d\t0\tfolder\tfolder\nf\t8192\tremote.bin\tremote.bin\n")
	m := &anchorManager{helper: p.helper}
	read := func(rel string) cfapiAnswer {
		t.Helper()
		a, e := m.call(t.Context(), rel+"\n", "tree-states", "--root", root)
		if e != nil || !a.OK || len(a.States) != 1 || !a.States[0].OK {
			t.Fatalf("state %s: %+v %v", rel, a, e)
		}
		return a.States[0]
	}
	set := func(rel string, state cfapiAnswer, clean bool, input string) error {
		t.Helper()
		flag := "0"
		if clean {
			flag = "1"
		}
		p.write(fmt.Sprintf("directory-set\tprobe\t%s\t%s\t%s\t%s\t%d\n%s", rel, state.USN, state.Identity, flag, strings.Count(input, "\n"), input))
		select {
		case answer := <-p.reply:
			if answer[2] != hresultOK {
				return errors.New(answer[2])
			}
			return nil
		case <-time.After(10 * time.Second):
			t.Fatal("directory acknowledgement timed out")
			return nil
		}
	}
	folder := read("folder")
	if err := set("folder", folder, false, ""); err != nil {
		t.Fatal("clear", err)
	}
	folder = read("folder")
	if folder.InSync {
		t.Fatal("directory not cleared")
	}
	if err := set("folder", folder, true, ""); err != nil {
		t.Fatal("empty directory", err)
	}
	if !read("folder").InSync {
		t.Fatalf("empty directory not confirmed: %+v", read("folder"))
	}
	// Adding an ordinary file cannot be hidden by confirmation of its parent.
	if err := os.WriteFile(filepath.Join(root, "folder", "local.txt"), []byte("not published"), 0600); err != nil {
		t.Fatal(err)
	}
	folder = read("folder")
	if err := set("folder", folder, true, ""); err == nil {
		t.Fatal("unknown extra child accepted")
	}
	if read("folder").InSync {
		t.Fatal("unknown child left the old parent marker clean")
	}
	folder = read("folder")
	if err := set("folder", folder, false, ""); err != nil {
		t.Fatal(err)
	}
	p.accept("folder/local.txt", false)
	local := read("folder/local.txt")
	folder = read("folder")
	input := fmt.Sprintf("local.txt\t%s\t%s\n", local.USN, local.Identity)
	if err := set("folder", folder, true, input); err == nil {
		t.Fatal("unpublished child accepted")
	}
	if read("folder/local.txt").InSync {
		t.Fatal("child was falsely marked clean")
	}
	p.accept("folder/local.txt", true)
	local = read("folder/local.txt")
	folder = read("folder")
	input = fmt.Sprintf("local.txt\t%s\t%s\n", local.USN, local.Identity)
	if err := set("folder", folder, true, input); err != nil {
		t.Fatal("clean local directory", err)
	}
	if !read("folder").InSync {
		t.Fatal("parent remained pending")
	}
	// A newer child cannot be acknowledged with an earlier observation.
	if err := os.WriteFile(filepath.Join(root, "folder", "local.txt"), []byte("later edit"), 0600); err != nil {
		t.Fatal(err)
	}
	folder = read("folder")
	if err := set("folder", folder, true, input); err == nil {
		t.Fatal("stale child accepted")
	}
	folder = read("folder")
	if err := set("folder", folder, false, ""); err != nil {
		t.Fatal(err)
	}
	old := folder
	if err := os.Mkdir(filepath.Join(root, "folder", "new"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := set("folder", old, false, ""); err == nil {
		t.Fatal("stale directory USN accepted")
	}
	// Root can be confirmed without converting it or pinning any future child.
	rootState := read(".")
	remote := read("remote.bin")
	folder = read("folder")
	input = fmt.Sprintf("folder\t%s\t%s\nremote.bin\t%s\t%s\n", folder.USN, folder.Identity, remote.USN, remote.Identity)
	if err := set(".", rootState, true, input); err == nil {
		t.Fatal("pending child directory accepted")
	}
	// Known byte-free remote children are valid evidence, not a hydration request.
	if err := set(".", read("."), false, ""); err != nil {
		t.Fatal("root pending", err)
	}
	select {
	case request := <-p.fetch:
		t.Fatal("metadata confirmation fetched", request)
	default:
	}
	if !read("remote.bin").Partial {
		t.Fatal("remote content was materialized")
	}
	if got, err := os.ReadFile(filepath.Join(root, "folder", "local.txt")); err != nil || string(got) != "later edit" {
		t.Fatal("local bytes changed", err)
	}
	// Child names are canonical names, never paths/private data selections.
	for _, bad := range []string{"../remote.bin", ".svn", ".filees", "local.txt/local.txt"} {
		if err := set("folder", read("folder"), true, strings.Replace(input, "folder\t", bad+"\t", 1)); err == nil {
			t.Fatal("invalid child name admitted", bad)
		}
	}
}

func TestAnchorDirectoryNativeRemoteAndNested(t *testing.T) {
	root := t.TempDir()
	p := newLocalStateProbe(t, root, "", "d\t0\tfolder\tfolder\nf\t8192\tremote.bin\tremote.bin\n")
	m := &anchorManager{helper: p.helper}
	// Connected command creates one nested remote placeholder, no data.
	p.write("tree-set\tprobe\tfolder/leaf.bin\tf\t8192\t\tfolder/leaf.bin\t0")
	select {
	case reply := <-p.reply:
		if reply[2] != hresultOK {
			t.Fatal(reply)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("seed timeout")
	}
	read := func(rel string) cfapiAnswer {
		a, e := m.call(t.Context(), rel+"\n", "tree-states", "--root", root)
		if e != nil || len(a.States) != 1 || !a.States[0].OK {
			t.Fatal(a, e)
		}
		return a.States[0]
	}
	set := func(dir string, desc []string) {
		t.Helper()
		parent := read(dir)
		var input []string
		for _, rel := range desc {
			s := read(rel)
			name := rel
			if dir != "." {
				name = strings.TrimPrefix(name, dir+"/")
			}
			input = append(input, fmt.Sprintf("%s\t%s\t%s", name, s.USN, s.Identity))
		}
		packet := fmt.Sprintf("directory-set\tprobe\t%s\t%s\t%s\t1\t%d", dir, parent.USN, parent.Identity, len(input))
		if len(input) > 0 {
			packet += "\n" + strings.Join(input, "\n")
		}
		p.write(packet)
		select {
		case reply := <-p.reply:
			if reply[2] != hresultOK {
				t.Fatal("confirm", dir, reply)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("ACK timeout")
		}
	}
	set("folder", []string{"folder/leaf.bin"})
	set(".", []string{"folder", "folder/leaf.bin", "remote.bin"})
	if !read(".").InSync {
		t.Log("sync root does not expose placeholder InSync; ACK is separate from hydration badge")
	}
	if !read("folder").InSync {
		t.Fatal("nested directory remained pending")
	}
	for _, file := range []string{"folder/leaf.bin", "remote.bin"} {
		if !read(file).Partial {
			t.Fatal("hydration", file)
		}
	}
	select {
	case request := <-p.fetch:
		t.Fatal("unexpected fetch", request)
	default:
	}
}
