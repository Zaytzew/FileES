//go:build windows && native_cfapi_probe && !nocfapi

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filees/pkg/client"
	"filees/pkg/commit"
	"filees/pkg/ipcserver"
	"filees/pkg/localrepo"
	"filees/pkg/talk"
)

// Lost post-validation completion must be recovered by the regular metadata
// observer, not require another explicit download or disable the commit fence.
func TestAnchorObserverRecoversVerifiedUnadoptedDownload(t *testing.T) {
	for _, tc := range []struct{ legacy, edited, held, busy bool }{
		{}, {legacy: true}, {edited: true}, {held: true}, {busy: true},
	} {
		t.Run(fmt.Sprintf("legacy=%v/edited=%v/held=%v/busy=%v", tc.legacy, tc.edited, tc.held, tc.busy), func(t *testing.T) {
			root := t.TempDir()
			cli, admin, native := probeTool(t, "FILEES_PROBE_SVN"), probeTool(t, "FILEES_PROBE_SVNADMIN"), probeTool(t, "FILEES_SVN_PROBE")
			repo, source, point := filepath.Join(root, "repo"), filepath.Join(root, "source"), filepath.Join(root, "point")
			probeRun(t, root, admin, "create", repo)
			if err := os.MkdirAll(filepath.Join(source, "folder"), 0700); err != nil {
				t.Fatal(err)
			}
			data := []byte("verified bytes; never overwrite")
			content := filepath.Join(source, "folder", "doc.txt")
			if err := os.WriteFile(content, data, 0600); err != nil {
				t.Fatal(err)
			}
			uri := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(repo)}).String()
			probeRun(t, root, cli, "import", "-q", "-m", "verified orphan fixture", source, uri)
			probeRun(t, root, cli, "checkout", "-q", "--depth", "empty", uri, point)
			if err := os.Mkdir(filepath.Join(point, ".filees"), 0700); err != nil {
				t.Fatal(err)
			}
			rel := "folder/doc.txt"
			identity, _ := anchorRemoteIdentity(rel, 1, int64(len(data)))
			if tc.legacy {
				identity = rel
				seed, _ := json.Marshal(anchorSeed{Schema: anchorSeedSchema, Revision: 1, Files: 1, Dirs: 1})
				if err := os.WriteFile(anchorSeedPath(point), seed, 0600); err != nil {
					t.Fatal(err)
				}
			}
			p := newLocalStateProbeWithSetup(t, point, content, "d\t0\tfolder\tfolder\n", func(pre *anchorManager) {
				answer, err := pre.call(t.Context(), fmt.Sprintf("f\t%d\t%s\tdoc.txt\n", len(data), identity), "placeholders", "--root", point, "--rel", "folder")
				if err != nil || !answer.OK {
					t.Fatal(answer, err)
				}
			})
			svn := client.New(client.Options{SvnPath: cli, NativeSVNPath: native, Timeout: time.Minute})
			service := &commit.Service{Cli: svn, Anchor: true, RepoURL: uri}
			service.BindWorkingCopy("fixture", point)
			server := ipcserver.New("unused")
			state := server.RegisterRepoAccess("fixture", uri, point, "server", "rw")
			intent := &sync.Mutex{}
			adoptions := 0
			state.SetAdoptFunc(func(ctx context.Context, path string, rev int64) error {
				if !intent.TryLock() {
					t.Fatal("observer adoption holds lifecycle mutex")
				}
				intent.Unlock()
				adoptions++
				if tc.busy && adoptions == 1 {
					return commit.ErrLocalStatusBusy
				}
				return service.AdoptPath(ctx, point, path, rev)
			})
			state.SetLocalStatusFunc(func(ctx context.Context, paths []string, confirm func([]client.StatusEntry) error) error {
				return service.WithLocalStatus(ctx, point, paths, confirm)
			})
			m := &anchorManager{helper: p.helper, repos: server.RepoState, localIntentMu: intent, newSVN: func(string) (client.Client, error) { return svn, nil }}
			record := localrepo.Record{ServerID: "server", RepoID: "fixture", RepoURL: uri, LocalPath: point}
			if answer, err := m.call(t.Context(), "", "hydrate", "--root", point, "--rel", rel); err != nil || !answer.OK {
				t.Fatal(answer, err)
			}
			if err := m.verifyAnchorIntegrity(t.Context(), record, identity, 1); err != nil {
				t.Fatal(err)
			}
			proof, err := commit.ReadAnchorIntegrity(point, rel)
			if err != nil || proof.Phase != "verified" {
				t.Fatal("no verified receipt", proof, err)
			}
			before, err := svn.Status(t.Context(), point, []string{rel})
			if err != nil || len(before) != 1 || before[0].Item != "unversioned" {
				t.Fatal("fixture already adopted", before, err)
			}
			// Replace only the fixture provider with the real daemon bridge so
			// the test also proves the final guarded state-set ACK, not just SVN.
			p.stop()
			bridgeCtx, bridgeCancel := context.WithCancel(t.Context())
			streams, err := startAnchorHelper(bridgeCtx, p.helper, point)
			if err != nil {
				bridgeCancel()
				t.Fatal(err)
			}
			connected := make(chan struct{})
			bridge := &anchorBridge{root: point, retainLocal: true, log: talk.With("orphan-fixture"), onConnected: func(context.Context) { close(connected) }}
			bridge.materialize = func(context.Context, string) (string, int64, error) {
				t.Error("fully resident orphan unexpectedly refetched")
				return "", 0, errors.New("unexpected fetch")
			}
			done := make(chan error, 1)
			go func() { done <- bridge.serve(bridgeCtx, streams) }()
			t.Cleanup(func() { bridgeCancel(); streams.abort(); <-done })
			select {
			case <-connected:
			case <-time.After(5 * time.Second):
				t.Fatal("fixture bridge not connected")
			}
			want := data
			if tc.edited || tc.held {
				want = bytes.Clone(data)
				want[0] ^= 1
				if err := os.WriteFile(filepath.Join(point, filepath.FromSlash(rel)), want, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.held {
				// Simulate a new transfer whose changed bytes have NOT passed read-back.
				if err := commit.BeginAnchorIntegrity(point, &proof, true); err != nil {
					t.Fatal(err)
				}
			}
			cursor := ""
			if tc.busy {
				if err := m.refreshLocalStates(t.Context(), record, bridge, &cursor); !errors.Is(err, commit.ErrLocalStatusBusy) {
					t.Fatal("busy adoption not retained", err)
				}
			}
			if err := m.refreshLocalStates(t.Context(), record, bridge, &cursor); err != nil {
				t.Fatal(err)
			}
			rows, err := svn.Status(t.Context(), point, []string{rel})
			item, calls := "normal", 1
			if tc.edited {
				item = "modified"
			}
			if tc.held {
				item, calls = "unversioned", 0
			}
			if tc.busy {
				calls = 2
			}
			if err != nil || len(rows) != 1 || rows[0].Item != item || adoptions != calls {
				t.Fatalf("verified orphan not recovered: rows=%+v adoptions=%d err=%v", rows, adoptions, err)
			}
			if tc.held && commit.CheckAnchorIntegrity(point, []string{rel}) == nil {
				t.Fatal("unknown difference lost its publication fence")
			}
			if !tc.held {
				// Adoption can change USN; the next observation supplies a fresh
				// token and must finish the Local marker before publication resumes.
				if err := m.refreshLocalStates(t.Context(), record, bridge, &cursor); err != nil {
					t.Fatal(err)
				}
				local := p.state(rel)
				if !local.Local || local.Partial || local.InSync == tc.edited {
					t.Fatalf("completion ACK missing or dirty edit marked clean: %+v", local)
				}
			}
			got, err := os.ReadFile(filepath.Join(point, filepath.FromSlash(rel)))
			if err != nil || !bytes.Equal(got, want) {
				t.Fatal("observer changed downloaded bytes", err)
			}
		})
	}
}

// Reproduce a provider/daemon interruption AFTER Windows received all bytes,
// but BEFORE any SVN adoption. No fabricated local marker or NODES edit.
func prehydrateAnchorWithoutAdoption(t *testing.T, m *anchorManager, record localrepo.Record, rel, source string) {
	t.Helper()
	if err := m.prepare(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	streams, err := startAnchorHelper(ctx, m.helper, record.LocalPath)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	reader := bufio.NewScanner(streams.stdout)
	if !reader.Scan() || !strings.Contains(reader.Text(), `"ok":true`) {
		cancel()
		t.Fatal("pre-hydration provider did not connect")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for reader.Scan() {
			fields := strings.Split(reader.Text(), "\t")
			if len(fields) >= 5 && fields[0] == "fetch" {
				reply := "err\t" + fields[1] + "\tunexpected fixture path\n"
				if fields[4] == rel {
					reply = "ok\t" + fields[1] + "\t" + source + "\n"
				}
				_, _ = io.WriteString(streams.stdin, reply)
			}
		}
	}()
	answer, hydrateErr := m.call(t.Context(), "", "hydrate", "--root", record.LocalPath, "--rel", rel)
	cancel()
	_ = streams.wait()
	<-done
	if hydrateErr != nil || !answer.OK {
		t.Fatalf("pre-hydration: %+v %v", answer, hydrateErr)
	}
	state, err := m.call(t.Context(), "", "file-state", "--root", record.LocalPath, "--rel", rel)
	if err != nil || !state.OK || state.Partial || state.Local || state.Identity != rel {
		t.Fatalf("not a complete unadopted placeholder: %+v %v", state, err)
	}
	t.Log(fmt.Sprintf("real complete remote fixture without adoption: %s", rel))
}

func TestAnchorRecoveryAdoptPreservesNewerBASEAndLocalEdits(t *testing.T) {
	root := t.TempDir()
	cli, admin, native := probeTool(t, "FILEES_PROBE_SVN"), probeTool(t, "FILEES_PROBE_SVNADMIN"), probeTool(t, "FILEES_SVN_PROBE")
	repo, source, wc := filepath.Join(root, "repo"), filepath.Join(root, "source"), filepath.Join(root, "wc")
	probeRun(t, root, admin, "create", repo)
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "doc.txt"), []byte("server base"), 0600); err != nil {
		t.Fatal(err)
	}
	uri := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(repo)}).String()
	probeRun(t, root, cli, "import", "-q", "-m", "base r1", source, uri)
	probeRun(t, root, cli, "mkdir", "-q", "-m", "advance to r2", uri+"/later")
	probeRun(t, root, cli, "checkout", "-q", uri, wc)
	path := filepath.Join(wc, "doc.txt")
	if err := os.WriteFile(path, []byte("keep unpublished edits"), 0600); err != nil {
		t.Fatal(err)
	}
	probeRun(t, wc, cli, "propset", "filees:local-probe", "keep property", "doc.txt")
	svn := client.New(client.Options{SvnPath: cli, NativeSVNPath: native, Timeout: time.Minute})
	service := &commit.Service{Cli: svn}
	service.BindWorkingCopy("fixture", wc)
	if err := service.AdoptPath(t.Context(), wc, "doc.txt", 1); err != nil {
		t.Fatal(err)
	}
	base, err := exec.Command(cli, "info", "--show-item", "revision", path).Output()
	if err != nil || strings.TrimSpace(string(base)) != "2" {
		t.Fatalf("BASE rewound: %s %v", base, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "keep unpublished edits" {
		t.Fatal("local bytes changed", string(data), err)
	}
	property, err := exec.Command(cli, "propget", "--strict", "filees:local-probe", path).Output()
	if err != nil || string(property) != "keep property" {
		t.Fatal("local property changed", string(property), err)
	}
}

func TestAnchorExplicitDownloadRecoversCompletePinnedFileWithoutFetch(t *testing.T) {
	root := t.TempDir()
	cli, admin, native := probeTool(t, "FILEES_PROBE_SVN"), probeTool(t, "FILEES_PROBE_SVNADMIN"), probeTool(t, "FILEES_SVN_PROBE")
	repo, source, point := filepath.Join(root, "repo"), filepath.Join(root, "source"), filepath.Join(root, "point")
	probeRun(t, root, admin, "create", repo)
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	data := []byte("pinned recovery bytes")
	content := filepath.Join(source, "doc.txt")
	if err := os.WriteFile(content, data, 0600); err != nil {
		t.Fatal(err)
	}
	uri := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(repo)}).String()
	probeRun(t, root, cli, "import", "-q", "-m", "pinned r1", source, uri)
	probeRun(t, root, cli, "checkout", "-q", "--depth", "empty", uri, point)
	if err := os.Mkdir(filepath.Join(point, ".filees"), 0700); err != nil {
		t.Fatal(err)
	}
	id, _ := anchorRemoteIdentity("doc.txt", 1, int64(len(data)))
	p := newLocalStateProbe(t, point, content, fmt.Sprintf("f\t%d\t%s\tdoc.txt\n", len(data), id))
	pre := &anchorManager{helper: p.helper}
	got, err := pre.call(t.Context(), "", "hydrate", "--root", point, "--rel", "doc.txt")
	if err != nil || !got.OK {
		t.Fatal(got, err)
	}
	if state := p.state("doc.txt"); state.Partial || state.Local {
		t.Fatal("not complete remote", state)
	}
	// Consume only the pre-hydration request. The explicit recovery below
	// must not depend on another request, nor download these bytes again.
	select {
	case <-p.fetch:
	case <-time.After(time.Second):
		t.Fatal("missing fixture fetch")
	}
	svn := client.New(client.Options{SvnPath: cli, NativeSVNPath: native, Timeout: time.Minute})
	service := &commit.Service{Cli: svn}
	service.BindWorkingCopy("fixture", point)
	server := ipcserver.New("unused")
	state := server.RegisterRepoAccess("fixture", uri, point, "server", "rw")
	state.SetAdoptFunc(func(ctx context.Context, rel string, rev int64) error { return service.AdoptPath(ctx, point, rel, rev) })
	state.SetLocalStatusFunc(func(ctx context.Context, paths []string, confirm func([]client.StatusEntry) error) error {
		return service.WithLocalStatus(ctx, point, paths, confirm)
	})
	m := &anchorManager{helper: p.helper, repos: server.RepoState, newSVN: func(string) (client.Client, error) { return svn, nil }}
	record := localrepo.Record{ServerID: "server", RepoID: "fixture", RepoURL: uri, LocalPath: point}
	if err := m.downloadFile(t.Context(), record, "doc.txt"); err != nil {
		t.Fatal(err)
	}
	rows, err := svn.Status(t.Context(), point, []string{"doc.txt"})
	if err != nil || len(rows) != 1 || rows[0].Item != "normal" {
		t.Fatal("not adopted", rows, err)
	}
	select {
	case request := <-p.fetch:
		t.Fatalf("complete file refetched: %v", request)
	default:
	}
}
