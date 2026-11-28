//go:build windows && native_cfapi_probe && !nocfapi

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filees/pkg/client"
	"filees/pkg/commit"
	"filees/pkg/config"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"filees/pkg/talk"
	"golang.org/x/sys/windows"
)

func TestAnchorRecoveryRetainNativePinsResidentObject(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%t", partial), func(t *testing.T) {
			root := t.TempDir()
			data := bytes.Repeat([]byte("fixture bytes not deletion authority\n"), 1<<18)
			source := filepath.Join(t.TempDir(), "source.bin")
			if err := os.WriteFile(source, data, 0600); err != nil {
				t.Fatal(err)
			}
			identity, _ := anchorRemoteIdentity("resident.bin", 7, int64(len(data)))
			p := newLocalStateProbe(t, root, source, fmt.Sprintf("f\t%d\t%s\tresident.bin\n", len(data), identity))
			path := filepath.Join(root, "resident.bin")
			if partial {
				wide, _ := windows.UTF16PtrFromString(path)
				file, err := windows.CreateFile(wide, windows.FILE_READ_ATTRIBUTES|windows.WRITE_DAC, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
				if err != nil {
					t.Fatal(err)
				}
				hr, _, _ := windows.NewLazySystemDLL("cldapi.dll").NewProc("CfHydratePlaceholder").Call(uintptr(file), uintptr(len(data)-4096), 4096, 0, 0)
				windows.CloseHandle(file)
				if uint32(hr) != 0 {
					t.Fatalf("partial hydration 0x%08x", hr)
				}
			} else {
				probeRun(t, root, p.helper, "hydrate", "--root", root, "--rel", "resident.bin")
			}
			select {
			case <-p.fetch:
			default:
				t.Fatal("fixture was not hydrated")
			}
			// Windows may validate the first block as well as the requested
			// tail while completing this explicit fixture hydration.
			for len(p.fetch) != 0 {
				<-p.fetch
			}
			before, err := inspectAnchorDeleteFileState(t.Context(), p.helper, root, "resident.bin")
			if err != nil || !anchorProjectionRetainState(before) || before.Partial != partial {
				t.Fatal("resident fixture", before, err)
			}
			// Finish the explicit range request's validation callback before
			// measuring the metadata-only operation, then take a fresh proof.
			for len(p.fetch) != 0 {
				<-p.fetch
			}
			before, err = inspectAnchorDeleteFileState(t.Context(), p.helper, root, "resident.bin")
			if err != nil {
				t.Fatal(err)
			}
			noFetch := func(stage string) {
				t.Helper()
				select {
				case request := <-p.fetch:
					t.Fatal(stage, request)
				default:
				}
			}
			noFetch("after fixture metadata")
			retain := func(id, usn string) string {
				p.write(strings.Join([]string{"recovery-retain", "fixture", "resident.bin", identity, fmt.Sprint(len(data)), id, usn}, "\t"))
				select {
				case reply := <-p.reply:
					return reply[2]
				case <-time.After(10 * time.Second):
					t.Fatal("retain timed out")
					return ""
				}
			}
			if retain("0:1", before.USN) == hresultOK || retain(before.FileID, "1") == hresultOK {
				t.Fatal("stale object accepted")
			}
			noFetch("after stale retain")
			if !partial {
				wide, _ := windows.UTF16PtrFromString(path)
				writer, err := windows.CreateFile(wide, windows.FILE_APPEND_DATA, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_OPEN_NO_RECALL, 0)
				if err != nil {
					t.Fatal(err)
				}
				hr := retain(before.FileID, before.USN)
				windows.CloseHandle(writer)
				if hr == hresultOK {
					t.Fatal("concurrent writer accepted")
				}
			}
			for range 2 {
				if hr := retain(before.FileID, before.USN); hr != hresultOK {
					t.Fatal("retain/replayed ACK", hr)
				}
			}
			noFetch("after exact retain")
			nextIdentity, _ := anchorRemoteIdentity("resident.bin", 8, int64(len(data)))
			for _, mutation := range []struct {
				size             int
				identity, remove string
				allowed          bool
			}{
				{len(data), identity, "0", true},
				{len(data), nextIdentity, "0", false},
				{len(data) + 1, identity, "0", false},
				{len(data), identity, "1", false},
			} {
				p.write(strings.Join([]string{"tree-set", "fixture", "resident.bin", "f", fmt.Sprint(mutation.size), identity, mutation.identity, mutation.remove}, "\t"))
				select {
				case reply := <-p.reply:
					if (reply[2] == hresultOK) != mutation.allowed {
						t.Fatal("resident no-op/mutation admission", mutation, reply)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("resident tree check timed out")
				}
			}
			noFetch("after resident tree no-op/refusals")
			after, err := inspectAnchorDeleteFileState(t.Context(), p.helper, root, "resident.bin")
			if err != nil || after.FileID != before.FileID || after.USN != before.USN || after.OnDisk != before.OnDisk || after.Modified != before.Modified || !anchorProjectionRetainState(after) {
				t.Fatal("retention mutated object", before, after, err)
			}
			if !partial {
				got, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(got, data) {
					t.Fatal("resident bytes changed", err)
				}
			}
			select {
			case request := <-p.fetch:
				t.Fatal("retention hydrated", request)
			default:
			}
			if !partial {
				// Adoption refuses partial data; use a fully resident local edit
				// to check the actual refusal instead of forging clean metadata.
				if hr := p.set("resident.bin", after.USN, false); hr != hresultOK {
					t.Fatal("dirty fixture", hr)
				}
				dirty, err := inspectAnchorDeleteFileState(t.Context(), p.helper, root, "resident.bin")
				if err != nil || anchorProjectionRetainState(dirty) || retain(dirty.FileID, dirty.USN) == hresultOK {
					t.Fatal("dirty object accepted", dirty, err)
				}
				if hr := p.set("resident.bin", dirty.USN, true); hr != hresultOK {
					t.Fatal(hr)
				}
				local, err := inspectAnchorDeleteFileState(t.Context(), p.helper, root, "resident.bin")
				if err != nil || !anchorProjectionLocalState(local) {
					t.Fatal(local, err)
				}
				retainLocal := func(id, usn string) string {
					p.write(strings.Join([]string{"recovery-retain-local", "fixture", "resident.bin", local.Identity, fmt.Sprint(len(data)), id, usn}, "\t"))
					select {
					case reply := <-p.reply:
						return reply[2]
					case <-time.After(10 * time.Second):
						t.Fatal("local retain timeout")
						return ""
					}
				}
				if retainLocal("0:1", local.USN) == hresultOK || retainLocal(local.FileID, "1") == hresultOK {
					t.Fatal("local stale binding accepted")
				}
				wide, _ := windows.UTF16PtrFromString(path)
				writer, e := windows.CreateFile(wide, windows.FILE_APPEND_DATA, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_OPEN_NO_RECALL, 0)
				if e != nil {
					t.Fatal(e)
				}
				hr := retainLocal(local.FileID, local.USN)
				windows.CloseHandle(writer)
				if hr == hresultOK {
					t.Fatal("local active writer accepted")
				}
				for range 2 {
					if hr := retainLocal(local.FileID, local.USN); hr != hresultOK {
						t.Fatal("local retained ACK", hr)
					}
				}
				after, err := inspectAnchorDeleteFileState(t.Context(), p.helper, root, "resident.bin")
				if err != nil || after.FileID != local.FileID || after.USN != local.USN || after.OnDisk != local.OnDisk || after.Identity != local.Identity {
					t.Fatal("local retain mutated data", after, err)
				}
				noFetch("after local retain")
			}
		})
	}
}

func TestAnchorRecoveryRemoveNativePinsObjectAndExcludesWriters(t *testing.T) {
	root := t.TempDir()
	identity, _ := anchorRemoteIdentity("remote.bin", 1, 4096)
	p := newLocalStateProbe(t, root, "", fmt.Sprintf("f\t4096\t%s\tremote.bin\n", identity))
	state, err := inspectAnchorDeleteFileState(t.Context(), p.helper, root, "remote.bin")
	if err != nil {
		t.Fatal(err)
	}
	remove := func(id, usn string) string {
		t.Helper()
		p.write(strings.Join([]string{"recovery-remove", "probe", "remote.bin", identity, "4096", id, usn}, "\t"))
		select {
		case reply := <-p.reply:
			return reply[2]
		case <-time.After(12 * time.Second):
			t.Fatal("bound remove ACK timeout")
			return ""
		}
	}
	if hr := remove("0:1", state.USN); hr == hresultOK {
		t.Fatal("foreign FileID removed")
	}
	if hr := remove(state.FileID, "1"); hr == hresultOK {
		t.Fatal("foreign USN removed")
	}
	path, _ := windows.UTF16PtrFromString(filepath.Join(root, "remote.bin"))
	h, err := windows.CreateFile(path, windows.FILE_APPEND_DATA, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatal(err)
	}
	hr := remove(state.FileID, state.USN)
	windows.CloseHandle(h)
	if hr == hresultOK {
		t.Fatal("concurrent writer was not excluded")
	}
	after, err := inspectAnchorDeleteFileState(t.Context(), p.helper, root, "remote.bin")
	if err != nil || after.FileID != state.FileID || !anchorDeleteRemoteState(after, identity) {
		t.Fatal("refusal changed placeholder", after, err)
	}
	if hr := remove(after.FileID, after.USN); hr != hresultOK {
		t.Fatal("exact remove", hr)
	}
	if _, err := os.Lstat(filepath.Join(root, "remote.bin")); !os.IsNotExist(err) {
		t.Fatal("exact object remains", err)
	}
	select {
	case fetch := <-p.fetch:
		t.Fatal("bound remove requested hydration", fetch)
	default:
	}
}

// Real SVN creates and retains its own file-remove work item. Neither fixture
// nor product inserts/deletes SQL rows. Only a disposable point is registered.
func TestAnchorSVNWorkQueueProjectionNative(t *testing.T) {
	for _, scenario := range []string{"resume", "lost-ack", "resident", "resident-lost-ack", "partial", "dirty", "replacement", "busy", "restore-obstruction", "local", "local-lost-ack", "local-dirty", "local-edited-clean", "local-no-proof", "local-after-adopt-pause", "local-remote-removed", "local-remote-changed", "local-replacement", "local-no-proof-preserve", "local-remote-removed-preserve", "local-remote-removed-preserve-ordinary", "local-remote-removed-preserve-unlisted", "local-no-proof-preserve-reverted"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			base := t.TempDir()
			repository, seed, point := filepath.Join(base, "repository"), filepath.Join(base, "seed"), filepath.Join(base, "point")
			cli, admin, native := probeTool(t, "FILEES_PROBE_SVN"), probeTool(t, "FILEES_PROBE_SVNADMIN"), probeTool(t, "FILEES_SVN_PROBE")
			probeRun(t, base, admin, "create", repository)
			if err := os.Mkdir(seed, 0700); err != nil {
				t.Fatal(err)
			}
			rel := "mobile/Camera/photo 新.bin"
			if strings.HasPrefix(scenario, "local-remote-removed") {
				rel = "mobile/Camera/photo.bin"
			} // stock CLI delete receives ANSI argv
			const second = "mobile/Camera/second.bin"
			firstData := []byte("seed")
			if scenario == "partial" {
				firstData = bytes.Repeat(firstData, 1<<20)
			}
			firstSize := int64(len(firstData))
			firstSizeText := fmt.Sprint(firstSize)
			if err := os.MkdirAll(filepath.Join(seed, "mobile", "Camera"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(seed, rel), firstData, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(seed, second), []byte("seed"), 0600); err != nil {
				t.Fatal(err)
			}
			uri := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(repository)}).String()
			probeRun(t, base, cli, "import", "-q", "-m", "isolated seed", seed, uri)
			probeRun(t, base, cli, "checkout", "-q", uri, point)
			canonicalURL, urlErr := exec.CommandContext(ctx, cli, "info", "--show-item", "url", point).Output()
			if urlErr != nil {
				t.Fatal(urlErr)
			}
			uri = strings.TrimSpace(string(canonicalURL))
			original, err := os.Stat(filepath.Join(point, rel))
			if err != nil {
				t.Fatal(err)
			}
			secondOriginal, err := os.Stat(filepath.Join(point, second))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(point, rel)); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(point, second)); err != nil {
				t.Fatal(err)
			}
			for _, directory := range []string{filepath.Join(point, "mobile", "Camera"), filepath.Join(point, "mobile")} {
				if err := os.Remove(directory); err != nil {
					t.Fatal("empty fixture directory", err)
				}
			}
			if err := os.MkdirAll(filepath.Join(point, ".filees", "state"), 0700); err != nil {
				t.Fatal(err)
			}
			identity, _ := anchorRemoteIdentity(rel, 1, firstSize)
			secondIdentity, _ := anchorRemoteIdentity(second, 1, 4)
			mobileID, _ := anchorRemoteIdentity("mobile", 1, 0)
			cameraID, _ := anchorRemoteIdentity("mobile/Camera", 1, 0)
			p := newLocalStateProbe(t, point, filepath.Join(seed, rel), fmt.Sprintf("d\t0\t%s\tmobile\n", mobileID))
			for _, command := range []string{
				strings.Join([]string{"tree-set", "fixture", "mobile/Camera", "d", "0", "", cameraID, "0"}, "\t"),
				strings.Join([]string{"tree-set", "fixture", rel, "f", firstSizeText, "", identity, "0"}, "\t"),
				strings.Join([]string{"tree-set", "fixture", second, "f", "4", "", secondIdentity, "0"}, "\t"),
			} {
				p.write(command)
				select {
				case reply := <-p.reply:
					if reply[2] != hresultOK {
						t.Fatal("nested seed", reply)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			// Avoid a content comparison when generating the interrupted task:
			// restore only the recorded fixture timestamp, not file bytes.
			if err := os.Chtimes(filepath.Join(point, rel), original.ModTime(), original.ModTime()); err != nil {
				t.Fatal(err)
			}
			metadata, err := inspectAnchorDeleteFileState(ctx, p.helper, point, rel)
			if err != nil {
				t.Fatal(err)
			}
			p.write(strings.Join([]string{"stream-set", "fixture", rel, metadata.USN, metadata.FileID, identity, firstSizeText}, "\t"))
			select {
			case reply := <-p.reply:
				if reply[2] != hresultOK {
					t.Fatal("fixture timestamp ACK", reply)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if err := os.Chtimes(filepath.Join(point, second), secondOriginal.ModTime(), secondOriginal.ModTime()); err != nil {
				t.Fatal(err)
			}
			secondState, err := inspectAnchorDeleteFileState(ctx, p.helper, point, second)
			if err != nil {
				t.Fatal(err)
			}
			p.write(strings.Join([]string{"stream-set", "fixture", second, secondState.USN, secondState.FileID, secondIdentity, "4"}, "\t"))
			select {
			case reply := <-p.reply:
				if reply[2] != hresultOK {
					t.Fatal("second fixture timestamp ACK", reply)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			cmd := exec.CommandContext(ctx, cli, "update", "--set-depth", "empty", "--revision", "1", point)
			output, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("old unbound deletion unexpectedly succeeded: %s", output)
			}
			t.Logf("original file-remove refusal: %s", output)
			select {
			case fetch := <-p.fetch:
				t.Fatalf("task creation requested hydration: %v", fetch)
			default:
			}
			var retained anchorDeleteFileState
			if strings.HasPrefix(scenario, "resident") || strings.HasPrefix(scenario, "local") || scenario == "dirty" || scenario == "partial" {
				if scenario == "partial" {
					wide, _ := windows.UTF16PtrFromString(filepath.Join(point, rel))
					file, openErr := windows.CreateFile(wide, windows.FILE_READ_ATTRIBUTES|windows.WRITE_DAC, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
					if openErr != nil {
						t.Fatal(openErr)
					}
					hr, _, _ := windows.NewLazySystemDLL("cldapi.dll").NewProc("CfHydratePlaceholder").Call(uintptr(file), uintptr(firstSize-4096), 4096, 0, 0)
					windows.CloseHandle(file)
					if uint32(hr) != 0 {
						t.Fatalf("partial hydration: 0x%08x", hr)
					}
				} else {
					probeRun(t, base, p.helper, "hydrate", "--root", point, "--rel", rel)
				}
				select {
				case <-p.fetch:
				default:
					t.Fatal("resident fixture did not fetch")
				}
				retained, err = inspectAnchorDeleteFileState(ctx, p.helper, point, rel)
				if scenario == "partial" {
					retained, err = inspectAnchorDeleteFileState(ctx, p.helper, point, rel)
				}
				if err != nil || !anchorProjectionRetainState(retained) {
					t.Fatal("resident fixture", retained, err)
				}
				if scenario == "dirty" {
					if hr := p.set(rel, retained.USN, false); hr != hresultOK {
						t.Fatal(hr)
					}
				}
				if strings.HasPrefix(scenario, "local") {
					if scenario == "local-edited-clean" {
						if err := os.WriteFile(filepath.Join(point, rel), []byte("edit"), 0600); err != nil {
							t.Fatal(err)
						}
						retained, err = inspectAnchorDeleteFileState(ctx, p.helper, point, rel)
						if err != nil {
							t.Fatal(err)
						}
					}
					if hr := p.set(rel, retained.USN, scenario != "local-dirty"); hr != hresultOK {
						t.Fatal("local fixture marker", hr)
					}
					retained, err = inspectAnchorDeleteFileState(ctx, p.helper, point, rel)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			p.stop()
			countQueue := func() string {
				t.Helper()
				command := exec.CommandContext(ctx, probeTool(t, "FILEES_PROBE_SQLITE"), "-readonly", filepath.Join(point, ".svn", "wc.db"), "PRAGMA query_only=ON; SELECT count(*) FROM WORK_QUEUE; SELECT count(*) FROM WC_LOCK;")
				raw, err := command.Output()
				if err != nil {
					t.Fatal("readonly queue counts", err)
				}
				return strings.Join(strings.Fields(string(raw)), "/")
			}
			if got := countQueue(); got != "4/1" {
				t.Fatal("fixture did not retain the expected SVN queue/lock", got)
			}
			authority := "svn+ssh://_filees-client@fixture/11111111-1111-4111-8111-111111111111"
			if strings.HasPrefix(scenario, "local") && !strings.HasPrefix(scenario, "local-no-proof") {
				sum := sha256.Sum256(firstData)
				proof := commit.AnchorIntegrityRecord{Path: rel, URL: authority, Identity: identity, FileID: retained.FileID, Revision: 1, Size: firstSize, SHA256: hex.EncodeToString(sum[:])}
				if err := commit.BeginAnchorIntegrity(point, &proof, false); err != nil {
					t.Fatal(err)
				}
				if err := commit.FinishAnchorIntegrity(point, proof, true, ""); err != nil {
					t.Fatal(err)
				}
			}
			store, err := localrepo.Open(filepath.Join(base, "lifecycle.json"))
			if err != nil {
				t.Fatal(err)
			}
			r, err := store.BeginAnchorAttach("lab", "repo", point, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = store.ApproveAttach(r.OperationID, "lab", "repo", authority, "rw"); err != nil {
				t.Fatal(err)
			}
			r, err = store.MarkAttached(r.OperationID, "repo")
			if err != nil {
				t.Fatal(err)
			}
			ipc := ipcserver.New("unused")
			state := ipc.RegisterRepoAccess("repo", authority, point, "lab", "rw")
			m := &anchorManager{helper: p.helper, profiles: filepath.Join(base, "profiles"), lifecycle: store, repos: ipc.RepoState, localIntentMu: &sync.Mutex{}, options: &anchorOptions{}, log: talk.With("projection-probe")}
			m.options.servers.Store(map[string]bool{"lab": true})
			guards, root, err := guardAnchorMoveState(r)
			if err != nil {
				t.Fatal(err)
			}
			closeAnchorReleaseGuards(guards)
			tree := anchorRemoteTree{Schema: "filees.anchor-tree/v1", Operation: r.OperationID, URL: authority, Root: root, Revision: 1,
				Nodes: []anchorRemoteNode{{HistoryTreeNode: client.HistoryTreeNode{Path: rel, Kind: "file", Size: firstSize}, Identity: identity}}}
			tree.Nodes = append(tree.Nodes, anchorRemoteNode{HistoryTreeNode: client.HistoryTreeNode{Path: second, Kind: "file", Size: 4}, Identity: secondIdentity})
			unlisted := scenario == "local-remote-removed-preserve-unlisted"
			if unlisted {
				tree.Nodes = tree.Nodes[1:] // Manifest already reflects the remote removal.
				tree.Revision = 2
			}
			for _, path := range []string{"mobile", "mobile/Camera"} {
				id, _ := anchorRemoteIdentity(path, 1, 0)
				tree.Nodes = append(tree.Nodes, anchorRemoteNode{HistoryTreeNode: client.HistoryTreeNode{Path: path, Kind: "dir"}, Identity: id})
			}
			if err = saveAnchorRemoteTree(r, tree); err != nil {
				t.Fatal(err)
			}
			command := exec.CommandContext(ctx, p.helper, "connect", "--root", point)
			out, childOut, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			command.Stdout = childOut
			input, err := command.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err = command.Start(); err != nil {
				t.Fatal(err)
			}
			childOut.Close()
			exited := make(chan struct{})
			var waitErr error
			go func() { waitErr = command.Wait(); close(exited) }()
			streams := &anchorHelperStreams{stdout: out, stdin: input, abort: func() { command.Process.Kill(); <-exited }, wait: func() error { <-exited; out.Close(); return waitErr }}
			connected := make(chan struct{})
			var fetches atomic.Int32
			bridge := &anchorBridge{root: point, onConnected: func(context.Context) { close(connected) },
				materializePinned: func(context.Context, string, int64, int64) (string, int64, error) {
					fetches.Add(1)
					return "", 0, errors.New("no hydration allowed")
				}}
			done := make(chan error, 1)
			go func() { done <- bridge.serve(ctx, streams) }()
			t.Cleanup(func() {
				cancel()
				streams.abort()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("provider bridge did not stop")
				}
			})
			select {
			case <-connected:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			m.running = map[string]anchorConnection{anchorKey(r): {root: point, repoURL: authority, ctx: ctx, providerCtx: ctx, bridge: bridge}}
			cfg := config.Repo{ID: "repo", ServerID: "lab", RepoURL: authority, LocalPath: point, Anchor: true}
			ordinary := scenario == "local-remote-removed-preserve-ordinary"
			if scenario == "local-replacement" || ordinary {
				probeRun(t, base, p.helper, "file-state", "--root", point, "--rel", rel)
				if err := os.Remove(filepath.Join(point, rel)); err != nil {
					t.Fatal(err)
				}
				replacement := firstData
				if ordinary {
					replacement = []byte("edit")
				}
				if err := os.WriteFile(filepath.Join(point, rel), replacement, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(scenario, "local-remote-removed") || scenario == "local-remote-changed" {
				editor := filepath.Join(base, "editor")
				probeRun(t, base, cli, "checkout", "-q", uri, editor)
				if strings.HasPrefix(scenario, "local-remote-removed") {
					if ordinary {
						probeRun(t, base, cli, "move", filepath.Join(editor, rel), filepath.Join(editor, "moved.pdf"))
					} else {
						probeRun(t, base, cli, "delete", filepath.Join(editor, rel))
					}
				} else {
					if err := os.WriteFile(filepath.Join(editor, rel), []byte("diff"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				probeRun(t, base, cli, "commit", "-q", "-m", "isolated HEAD change", editor)
			}
			lost := true
			replacedRel := ""
			var calls int
			svn := client.New(client.Options{NativeSVNPath: native, Timeout: time.Minute, ProjectionRemove: func(c context.Context, request client.ProjectionRemoval) error {
				calls++
				if scenario == "replacement" {
					replacedRel = request.Path
					st, err := inspectAnchorDeleteFileState(c, p.helper, point, request.Path)
					if err != nil {
						return err
					}
					if err := bridge.connectedCommand(c, "recovery-remove", "tree-set", request.Path, st.Identity, "4", st.FileID, st.USN); err != nil {
						return err
					}
					if err := os.WriteFile(filepath.Join(point, request.Path), []byte("keep local replacement"), 0600); err != nil {
						return err
					}
				}
				if err := m.projectSVNWorkItem(c, cfg, request); err != nil {
					return err
				}
				if strings.HasSuffix(scenario, "lost-ack") && lost && ((scenario != "resident-lost-ack" && scenario != "local-lost-ack") || request.Path == rel) {
					lost = false
					return errors.New("isolated lost reply after exact physical removal")
				}
				return nil
			}, ProjectionComplete: func(c context.Context, wc string) error {
				if scenario == "restore-obstruction" {
					if err := os.WriteFile(filepath.Join(point, rel), []byte("keep local restore obstruction"), 0600); err != nil {
						return err
					}
				}
				return m.completeSVNWorkItems(c, cfg)
			}})
			var recoveryPhase string
			service := &commit.Service{Cli: svn, Anchor: true, RepoURL: uri, RequireSVNMetadata: true, Logger: talk.With("replay-probe"),
				OnWorkingCopyRecovery: func(p *contract.WorkingCopyRecoveryStatus) {
					recoveryPhase = ""
					if p != nil {
						recoveryPhase = p.Phase
					}
				}}
			service.BindWorkingCopy("repo", point)
			state.SetRecoveryResolutionFunc(func(c context.Context, op func() error, paths []string) error {
				return service.WithRecoveryResolution(c, point, op, paths...)
			})
			state.SetLocalStatusFunc(func(c context.Context, paths []string, apply func([]client.StatusEntry) error) error {
				return service.WithLocalStatus(c, point, paths, apply)
			})
			reader := anchorBatchProbeReader{Client: svn, actual: uri, authority: authority}
			// The isolated recovery service has no poller. Observe the real
			// fixture HEAD before exercising the ordinary tree observer.
			head, observationErr := reader.Revision(ctx, authority)
			if observationErr != nil {
				t.Fatal("fixture HEAD observation", observationErr)
			}
			state.SetObservedHeadRevision(head)
			m.newSVN = func(string) (client.Client, error) { return reader, nil }
			if scenario == "local-after-adopt-pause" {
				paused := false
				m.newSVN = func(string) (client.Client, error) {
					return anchorProjectionPauseProbe{anchorBatchProbeReader: reader, paused: &paused}, nil
				}
			}
			if scenario == "busy" {
				m.localIntentMu.Lock()
			}
			_, err = service.RecoverWorkingCopy(ctx, point)
			if strings.Contains(scenario, "-preserve") {
				blockedRemoval := ordinary || unlisted
				if err == nil || !commit.HasPendingWorkingCopyRecovery(point) || (countQueue() != "0/0") != blockedRemoval || blockedRemoval && recoveryPhase != "decision_required" {
					t.Fatal("recovery did not retain local file/decision", err, countQueue())
				}
				if unlisted {
					var conflict *client.ProjectionConflictError
					if !errors.As(err, &conflict) || len(conflict.Files) != 1 || conflict.Files[0] != (client.ProjectionConflict{Path: rel, Reason: client.ProjectionUnlistedLocal}) {
						t.Fatal("missing decision for the native removal", err)
					}
					m.obstructedWork.Delete(r.OperationID) // No in-memory binding survives restart.
					if _, err := service.RecoverWorkingCopy(ctx, point); !errors.As(err, &conflict) {
						t.Fatal("failed to rebind pending removal", err)
					}
				}
				a := anchorBatchAdapter{manager: m}
				selection := contract.RepoAnchorPlanPayload{ServerID: "lab", RepoID: "repo", Path: ".", Action: "preserve"}
				plan, err := a.Plan(ctx, selection)
				if err != nil || plan.Files != 1 || len(plan.PreservePaths) != 1 || plan.PreservePaths[0] != rel {
					t.Fatal("preserve preview", plan, err)
				}
				if _, err := a.Execute(ctx, contract.RepoAnchorBatchPayload{RepoAnchorPlanPayload: selection, Fingerprint: strings.Repeat("0", 64)}); err == nil {
					t.Fatal("foreign plan accepted")
				}
				if ordinary {
					if len(plan.PreservePaths) != 1 || plan.PreservePaths[0] != rel {
						t.Fatal("preview omitted the obstructing path", plan)
					}
					if err := os.WriteFile(filepath.Join(point, rel), []byte("kept"), 0600); err != nil {
						t.Fatal(err)
					}
					if _, err := a.Execute(ctx, contract.RepoAnchorBatchPayload{RepoAnchorPlanPayload: selection, Fingerprint: plan.Fingerprint}); !errors.Is(err, ipcserver.ErrAnchorSelectionChanged) {
						t.Fatal("same-size edit accepted after preview", err)
					}
					plan, err = a.Plan(ctx, selection)
					if err != nil || plan.Files != 1 {
						t.Fatal("fresh preview after edit", err)
					}
				}
				if strings.HasSuffix(scenario, "-reverted") {
					uuid, err := reader.HistoryRepositoryUUID(ctx, authority)
					if err != nil {
						t.Fatal(err)
					}
					store, err := m.releaseStore()
					if err != nil {
						t.Fatal(err)
					}
					identity := anchorReleaseIdentity{ServerID: r.ServerID, RepoID: r.RepoID, RepoURL: r.RepoURL, RepoUUID: uuid, WC: point, Rel: rel, Revision: head}
					j, err := prepareAnchorReleaseJournal(ctx, store, identity, func(c context.Context) (cfapiAnswer, error) {
						return m.call(c, "", "file-state", "--root", point, "--rel", rel)
					})
					if err != nil {
						t.Fatal(err)
					}
					retained, err := j.inspect(ctx)
					if err != nil {
						t.Fatal(err)
					}
					pending := anchorRecoveryPreservation{Schema: "filees.recovery-preserve/v1", Operation: r.OperationID, Root: root, Fingerprint: plan.Fingerprint, Records: []anchorReleaseRecord{retained}}
					if err := writeAnchorReleaseJSONFileLimit(filepath.Dir(recoveryPreservePath(point)), filepath.Base(recoveryPreservePath(point)), pending, 1<<20); err != nil {
						t.Fatal(err)
					}
					if err := bridge.prepareRelease(ctx, rel, retained.USN, moveObjectID(retained.Source), retained.Size, retained.SHA256); err != nil {
						t.Fatal(err)
					}
				}
				result, err := a.Execute(ctx, contract.RepoAnchorBatchPayload{RepoAnchorPlanPayload: selection, Fingerprint: plan.Fingerprint})
				if err != nil || result.Completed != 1 {
					t.Fatal("preserve apply", result, err)
				}
				files, err := filepath.Glob(filepath.Join(base, "explorer-release", "*", "00.json"))
				if err != nil || len(files) != 1 {
					t.Fatal(files, err)
				}
				retained, err := readAnchorReleaseRecord(ctx, files[0])
				if err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(recoveryPreserveDestination(retained))
				want := firstData
				if ordinary {
					want = []byte("kept")
				}
				if err != nil || !bytes.Equal(got, want) {
					t.Fatal("original not preserved", err)
				}
				got, err = os.ReadFile(filepath.Join(filepath.Dir(files[0]), "data.bin"))
				if err != nil || !bytes.Equal(got, want) {
					t.Fatal("independent copy not preserved", err)
				}
				// Simulate loss of the reply after the original has moved, before
				// the caller observes retirement. A fresh request reuses the same
				// durable binding and verifies the exact archived FileID/hash.
				pending := anchorRecoveryPreservation{Schema: "filees.recovery-preserve/v1", Operation: r.OperationID, Root: root, Fingerprint: plan.Fingerprint, Records: []anchorReleaseRecord{retained}}
				if err := writeAnchorReleaseJSONFileLimit(filepath.Dir(recoveryPreservePath(point)), filepath.Base(recoveryPreservePath(point)), pending, 1<<20); err != nil {
					t.Fatal(err)
				}
				if ordinary {
					restarted := &commit.Service{Cli: svn, Anchor: true, RepoURL: uri, RequireSVNMetadata: true, Logger: talk.With("restart-probe"), OnWorkingCopyRecovery: service.OnWorkingCopyRecovery}
					restarted.BindWorkingCopy("repo", point)
					service = restarted
					recoveryPhase = ""
					if _, err := service.RecoverWorkingCopy(ctx, point); !errors.Is(err, commit.ErrWorkingCopyRecoveryPending) || recoveryPhase != "decision_required" {
						t.Fatal("interrupted preservation decision not restored", recoveryPhase, err)
					}
				}
				resumed, err := a.Plan(ctx, selection)
				if err != nil || resumed.Fingerprint != plan.Fingerprint {
					t.Fatal("lost reply preview", resumed, err)
				}
				result, err = a.Execute(ctx, contract.RepoAnchorBatchPayload{RepoAnchorPlanPayload: selection, Fingerprint: resumed.Fingerprint})
				if err != nil || result.Completed != 1 {
					t.Fatal("lost reply replay", result, err)
				}
				_, err = service.RecoverWorkingCopy(ctx, point)
				if err != nil || commit.HasPendingWorkingCopyRecovery(point) {
					t.Fatal("ordinary recovery did not finish", err)
				}
				if ordinary {
					after, err := reader.Revision(ctx, authority)
					if err != nil || after != head {
						t.Fatal("unexpected commit", after, err)
					}
					if raw, err := exec.CommandContext(ctx, cli, "cat", uri+"/moved.pdf").Output(); err != nil || !bytes.Equal(raw, firstData) {
						t.Fatal("server file changed", err)
					}
				}
				if unlisted {
					if after, err := reader.Revision(ctx, authority); err != nil || after != head {
						t.Fatal("preservation wrote to the server", after, err)
					}
					if _, err := os.Lstat(filepath.Join(point, rel)); !os.IsNotExist(err) {
						t.Fatal("retired path reappeared in the working copy", err)
					}
				}
				if countQueue() != "0/0" || fetches.Load() != 0 {
					t.Fatal("queue not drained or implicit hydration", countQueue(), fetches.Load())
				}
				return
			}
			if scenario == "local-dirty" || scenario == "local-edited-clean" || scenario == "local-no-proof" || scenario == "local-replacement" || scenario == "local-remote-removed" || scenario == "local-remote-changed" {
				if err == nil || !commit.HasPendingWorkingCopyRecovery(point) {
					t.Fatal("unsafe local object accepted", scenario, err)
				}
				cause := map[string]string{"local-dirty": "local file is dirty"}[scenario]
				if cause != "" && !strings.Contains(err.Error(), cause) {
					t.Fatal("unrelated failure, not the expected safety refusal", scenario, err)
				}
				if scenario == "local-remote-removed" || scenario == "local-remote-changed" || scenario == "local-edited-clean" {
					var decision *client.ProjectionConflictError
					if !errors.As(err, &decision) || recoveryPhase != "decision_required" || len(decision.Files) != 1 || decision.Files[0].Path != rel {
						t.Fatal("typed decision missing", err, recoveryPhase)
					}
					reason := client.ProjectionRemoteChanged
					if scenario == "local-remote-removed" {
						reason = client.ProjectionRemoteDeleted
					}
					if decision.Files[0].Reason != reason {
						t.Fatal(decision.Files)
					}
					_, retryErr := service.RecoverWorkingCopy(ctx, point)
					if !errors.As(retryErr, &decision) || !commit.HasPendingWorkingCopyRecovery(point) {
						t.Fatal("retry bypassed decision", retryErr)
					}
				}
				got, readErr := os.ReadFile(filepath.Join(point, rel))
				want := firstData
				if scenario == "local-edited-clean" {
					want = []byte("edit")
				}
				if readErr != nil || !bytes.Equal(got, want) || fetches.Load() != 0 {
					t.Fatal("local bytes lost or recalled", scenario, readErr)
				}
				return
			}
			if scenario == "local-after-adopt-pause" {
				if !errors.Is(err, client.ErrPullPaused) || !commit.HasPendingWorkingCopyRecovery(point) || countQueue() != "0/0" {
					t.Fatal("pause after adoption lost fence", err, countQueue())
				}
				service = &commit.Service{Cli: svn, Anchor: true, RepoURL: uri, RequireSVNMetadata: true, Logger: talk.With("replay-resume-probe")}
				service.BindWorkingCopy("repo", point)
				_, err = service.RecoverWorkingCopy(ctx, point)
			}
			if scenario == "dirty" {
				st, inspectErr := inspectAnchorDeleteFileState(ctx, p.helper, point, rel)
				if err == nil || !commit.HasPendingWorkingCopyRecovery(point) || st.FileID != retained.FileID || st.OnDisk != retained.OnDisk || inspectErr != nil || countQueue() == "0/0" {
					t.Fatal("dirty object/fence not preserved", st, err, inspectErr)
				}
				return
			}
			if scenario == "restore-obstruction" {
				if err == nil || !commit.HasPendingWorkingCopyRecovery(point) || recoveryPhase != "blocked" || countQueue() != "0/0" {
					t.Fatal("view restoration failure was declared complete", recoveryPhase, err)
				}
				b, readErr := os.ReadFile(filepath.Join(point, rel))
				if readErr != nil || string(b) != "keep local restore obstruction" {
					t.Fatal("local restore obstruction lost", readErr)
				}
				return
			}
			if scenario == "busy" {
				m.localIntentMu.Unlock()
				if err == nil || !commit.IsWorkingCopyRecoveryWaiting(err) || recoveryPhase != "waiting" {
					t.Fatal("local contention did not wait", recoveryPhase, err)
				}
				// The typed local wake survives the real native pipe refusal and
				// process failure, not merely a direct Go callback invocation.
				signal := recoverySignal(t, err)
				m.pumpRecoveryAdmission(false)
				select {
				case <-signal:
				default:
					t.Fatal("native recovery lost admission notification")
				}
				_, err = service.RecoverWorkingCopy(ctx, point)
			}
			if scenario == "replacement" {
				if calls != 1 {
					t.Fatal("replacement callback did not run", calls, err)
				}
				if err == nil || !commit.HasPendingWorkingCopyRecovery(point) {
					t.Fatal("replacement did not hold", err)
				}
				b, readErr := os.ReadFile(filepath.Join(point, replacedRel))
				if readErr != nil || string(b) != "keep local replacement" {
					t.Fatal("replacement lost", readErr)
				}
				return
			}
			if strings.HasSuffix(scenario, "lost-ack") {
				if err == nil || !commit.HasPendingWorkingCopyRecovery(point) {
					t.Fatal("lost ACK was accepted", err)
				}
				// A new service/process invocation resumes the very same SVN task.
				service = &commit.Service{Cli: svn, Anchor: true, RepoURL: uri, RequireSVNMetadata: true, Logger: talk.With("replay-resume-probe")}
				service.BindWorkingCopy("repo", point)
				_, err = service.RecoverWorkingCopy(ctx, point)
			}
			wantCalls := 2
			if scenario == "busy" || scenario == "resident-lost-ack" || scenario == "local-lost-ack" {
				wantCalls = 3
			}
			if err != nil || calls != wantCalls || commit.HasPendingWorkingCopyRecovery(point) {
				t.Fatal("replay did not finish", calls, err)
			}
			if got := countQueue(); got != "0/0" {
				t.Fatal("SVN work queue/lock survived positive completion", got)
			}
			for _, path := range []string{rel, second} {
				st, inspectErr := inspectAnchorDeleteFileState(ctx, p.helper, point, path)
				size := int64(4)
				if path == rel {
					size = firstSize
				}
				id, _ := anchorRemoteIdentity(path, 1, size)
				resident := path == rel && (strings.HasPrefix(scenario, "resident") || scenario == "partial")
				valid := anchorDeleteRemoteState(st, id)
				if resident {
					valid = anchorProjectionRetainState(st) && st.FileID == retained.FileID && st.OnDisk == retained.OnDisk && st.USN == retained.USN
				}
				if path == rel && strings.HasPrefix(scenario, "local") {
					valid = anchorProjectionLocalState(st) && st.FileID == retained.FileID && st.OnDisk == retained.OnDisk
				}
				if inspectErr != nil || !valid {
					t.Fatal("virtual view not restored before clearing fence", path, st, inspectErr)
				}
			}
			hints, err := loadAnchorRemoteTreeAt(r, root, anchorReprojectionPath(point))
			if err != nil || len(hints.Nodes) != 4 || hints.Projection == "" {
				t.Fatal("reprojection evidence lost", hints, err)
			}
			// Same server revision still contains this path. The actual observer
			// must consume the durable hint, not just a manually issued create.
			m.refreshRemoteTree(ctx, r, bridge, &anchorTreeRefresh{})
			st, err := inspectAnchorDeleteFileState(ctx, p.helper, point, rel)
			valid := anchorDeleteRemoteState(st, identity)
			if strings.HasPrefix(scenario, "local") {
				valid = anchorProjectionLocalState(st) && st.FileID == retained.FileID
				got, e := os.ReadFile(filepath.Join(point, rel))
				if e != nil || !bytes.Equal(got, firstData) {
					t.Fatal("local bytes changed", e)
				}
			}
			if strings.HasPrefix(scenario, "resident") || scenario == "partial" {
				valid = anchorProjectionRetainState(st) && st.FileID == retained.FileID && st.USN == retained.USN
				if scenario == "partial" {
					valid = valid && st.Partial && st.OnDisk == retained.OnDisk
				} else {
					got, readErr := os.ReadFile(filepath.Join(point, rel))
					if readErr != nil || !bytes.Equal(got, firstData) {
						t.Fatal("retained bytes", readErr)
					}
				}
			}
			if err != nil || !valid || fetches.Load() != 0 {
				t.Fatal("reprojection hydrated/changed data", st, err, fetches.Load())
			}
			completedHints, err := loadAnchorRemoteTreeAt(r, root, anchorReprojectionPath(point))
			if err != nil || completedHints.Projection != "" || len(completedHints.Nodes) != 0 {
				t.Fatal("observer did not retire acknowledged hint", completedHints, err)
			}
			// A partially finished observer must not retire a newer callback's
			// evidence, even when that callback selected the same path again.
			hints.Projection = "newer-operation"
			if err = saveAnchorRemoteTreeAt(r, hints, anchorReprojectionPath(point)); err != nil {
				t.Fatal(err)
			}
			current, err := loadAnchorRemoteTree(r, root)
			if err != nil {
				t.Fatal(err)
			}
			olderHints := hints
			olderHints.Projection = "older-operation"
			m.refreshRemoteTree(ctx, r, bridge, &anchorTreeRefresh{baseline: &current, target: &current, planned: true, hints: &olderHints, reprojection: "older-operation"})
			kept, err := loadAnchorRemoteTreeAt(r, root, anchorReprojectionPath(point))
			if err != nil || kept.Projection != "newer-operation" {
				t.Fatal("older observer lost newer evidence", kept, err)
			}
			check := exec.CommandContext(ctx, cli, "info", "--show-item", "revision", uri)
			raw, err := check.Output()
			if err != nil || strings.TrimSpace(string(raw)) != "1" {
				t.Fatal("local replay made a remote commit", string(raw), err)
			}
		})
	}
}
