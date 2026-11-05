package main

import (
	"context"
	"hash/fnv"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	contract "filees/pkg/contract/v1"

	"github.com/wailsapp/wails/v3/pkg/application"
)

type fakeHeadBrowserDaemon struct {
	lists        []contract.RepoHeadListPayload
	cats         []contract.RepoHeadCatPayload
	materialized []contract.RepoHeadMaterializePayload
	fills        []contract.RepoHeadFillPayload
	anchors      []contract.RepoAnchorCreatePayload
	releases     []contract.RepoAnchorReleasePayload
}

func (f *fakeHeadBrowserDaemon) AnchorRelease(_ context.Context, p contract.RepoAnchorReleasePayload) (*contract.RepoHeadWriteResult, error) {
	f.releases = append(f.releases, p)
	return &contract.RepoHeadWriteResult{Path: p.Path, State: "attached"}, nil
}

func (f *fakeHeadBrowserDaemon) AnchorCreate(_ context.Context, p contract.RepoAnchorCreatePayload) (*contract.RepoHeadWriteResult, error) {
	f.anchors = append(f.anchors, p)
	return &contract.RepoHeadWriteResult{LocalPath: p.LocalPath, State: "attaching", OperationID: "anchor-op"}, nil
}

func (f *fakeHeadBrowserDaemon) HeadList(_ context.Context, p contract.RepoHeadListPayload) (*contract.RepoHeadListResult, error) {
	f.lists = append(f.lists, p)
	return &contract.RepoHeadListResult{Path: p.Path, Entries: []contract.RepoHeadEntry{{Name: "art", Kind: "dir"}}}, nil
}

func (f *fakeHeadBrowserDaemon) HeadCat(_ context.Context, p contract.RepoHeadCatPayload) (*contract.RepoHeadCatResult, error) {
	f.cats = append(f.cats, p)
	return &contract.RepoHeadCatResult{Path: p.Path, File: filepath.Join(filepath.FromSlash("/tmp"), "preview.psd")}, nil
}

func (f *fakeHeadBrowserDaemon) HeadMaterialize(_ context.Context, p contract.RepoHeadMaterializePayload) (*contract.RepoHeadWriteResult, error) {
	f.materialized = append(f.materialized, p)
	return &contract.RepoHeadWriteResult{LocalPath: p.LocalPath, Path: p.Path, State: "attaching", OperationID: "op"}, nil
}

func (f *fakeHeadBrowserDaemon) HeadFill(_ context.Context, p contract.RepoHeadFillPayload) (*contract.RepoHeadWriteResult, error) {
	f.fills = append(f.fills, p)
	return &contract.RepoHeadWriteResult{State: "attached"}, nil
}

func (f *fakeHeadBrowserDaemon) RepoLifecycleStatus(_ context.Context, operationID string) (*contract.RepoLifecycleResult, error) {
	return &contract.RepoLifecycleResult{OperationID: operationID, State: "attached"}, nil
}

func headBrowserSnapshot() Snapshot {
	return Snapshot{
		Connected: true, Capabilities: []string{contract.CapRepoHeadBrowse},
		Servers: []ServerProjection{{ID: "office", DisplayName: "Biuro"}},
		Repositories: []RepoProjection{
			{ID: "remote", ServerID: "office", DisplayName: "Projekt: Atlas", Access: "rw"},
			{ID: "sparse", ServerID: "office", DisplayName: "Studio", Access: "r", Attached: true, Sparse: true, LocalPath: filepath.Join(filepath.FromSlash("/data"), "Studio")},
			{ID: "shelf", ServerID: "office", DisplayName: "Półka", Access: "r", Purpose: "upload_shelf"},
			{ID: "gone", ServerID: "office", DisplayName: "Usunięte", Access: "rw", ServerDeleted: true},
			{ID: "hidden", ServerID: "office", DisplayName: "Bez dostępu"},
		},
	}
}

func newTestHeadBrowser(snapshot Snapshot) (*HeadBrowserService, *fakeHeadBrowserDaemon) {
	daemon := &fakeHeadBrowserDaemon{}
	service := newHeadBrowserService(daemon, func() Snapshot { return snapshot },
		func(code, key string, _ map[string]string) string { return code + " " + key },
		func(_ string, fallback string) string { return fallback })
	return service, daemon
}

func TestHeadBrowserReleaseNeedsCurrentProviderAndFocus(t *testing.T) {
	snapshot := headBrowserSnapshot()
	snapshot.Capabilities = append(snapshot.Capabilities, contract.CapRepoAnchorRelease)
	service, daemon := newTestHeadBrowser(snapshot)
	service.projection = func() Snapshot { return snapshot }
	if err := service.Open("office", "sparse"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Release("docs/drawing.dwg"); err != nil {
		t.Fatal(err)
	}
	if len(daemon.releases) != 1 || daemon.releases[0] != (contract.RepoAnchorReleasePayload{ServerID: "office", RepoID: "sparse", Path: "docs/drawing.dwg"}) {
		t.Fatal("selection was not bound to focused repository", daemon.releases)
	}
	// A capability lost after opening the window must not leave a stale action.
	snapshot.Capabilities = []string{contract.CapRepoHeadBrowse}
	if _, err := service.Release("docs/drawing.dwg"); err == nil {
		t.Fatal("stale provider capability admitted")
	}
	snapshot.Capabilities = append(snapshot.Capabilities, contract.CapRepoAnchorRelease)
	for _, repo := range []string{"remote", "sparse"} {
		if err := service.Open("office", repo); err != nil {
			t.Fatal(err)
		}
		if repo == "sparse" {
			snapshot.Repositories[1].Sparse = false
		}
		if _, err := service.Release("drawing.dwg"); err == nil {
			t.Fatalf("release admitted for %s", repo)
		}
	}
	snapshot.Stale = true
	if _, err := service.Release("drawing.dwg"); err == nil {
		t.Fatal("stale projection admitted")
	}
	if len(daemon.releases) != 1 || len(daemon.materialized) != 0 || len(daemon.fills) != 0 {
		t.Fatal("refusal performed alternate action", daemon)
	}
}

func TestHeadBrowserFrontendBindingUsesBuildContextIDs(t *testing.T) {
	_ = application.New(application.Options{})
	bindings := application.NewBindings(nil, nil)
	service, _ := newTestHeadBrowser(headBrowserSnapshot())
	if err := bindings.Add(application.NewService(service)); err != nil {
		t.Fatal(err)
	}
	module, err := frontend.ReadFile("frontend/bindings/filees/cmd/filees-gui-wails/headbrowserservice.js")
	if err != nil {
		t.Fatal(err)
	}
	// Wails hashes "<package path>.<Type>.<Method>" with FNV-1a, and in the
	// released binary this package's path is "main". A test binary sees the
	// import path instead, so an ID read from bindings here would differ from
	// the one the application answers to - which is exactly how r1450 shipped
	// with "unknown bound method id" behind every button of this window.
	for _, method := range []string{"Open", "Context", "Repository", "List", "Preview", "OpenLocal", "Materialize", "Fill", "Release", "MoveFolder", "RecoverMove", "Operation", "Close", "PreserveRecovery"} {
		if bindings.Get(&application.CallOptions{MethodName: "filees/cmd/filees-gui-wails.HeadBrowserService." + method}) == nil {
			t.Fatalf("binding not found: %s", method)
		}
		sum := fnv.New32a()
		_, _ = sum.Write([]byte("main.HeadBrowserService." + method))
		id := strconv.FormatUint(uint64(sum.Sum32()), 10)
		if !strings.Contains(string(module), "export function "+method+"(") || !strings.Contains(string(module), "ByID("+id+"") {
			t.Fatalf("frontend module lacks %s with the released binary's ID %s", method, id)
		}
	}
	for _, internal := range []string{"lookup", "focused", "chooseAnchor", "openPath", "attachPlatform", "explorerFolder"} {
		if bindings.Get(&application.CallOptions{MethodName: "filees/cmd/filees-gui-wails.HeadBrowserService." + internal}) != nil {
			t.Fatalf("Go-only method %s was exposed to the WebView", internal)
		}
	}
}

// The window opens only on ordinary, readable, live repositories, and only
// against a daemon that serves the head commands.
func TestHeadBrowserOpensOnlyOnBrowsableRepositories(t *testing.T) {
	service, _ := newTestHeadBrowser(headBrowserSnapshot())
	for _, repo := range []string{"remote", "sparse"} {
		if err := service.Open("office", repo); err != nil {
			t.Fatalf("%s refused: %v", repo, err)
		}
	}
	for _, repo := range []string{"shelf", "gone", "hidden", "missing"} {
		if err := service.Open("office", repo); err == nil {
			t.Fatalf("%s was offered", repo)
		}
	}
	snapshot := headBrowserSnapshot()
	snapshot.Capabilities = nil
	older, _ := newTestHeadBrowser(snapshot)
	if err := older.Open("office", "remote"); err == nil {
		t.Fatal("offered against a daemon without the capability")
	}
}

// The first path asks for a parent folder and names the copy after the
// repository; a cancelled dialog asks the daemon for nothing.
func TestFirstPathAsksWhereTheCopyGoes(t *testing.T) {
	service, daemon := newTestHeadBrowser(headBrowserSnapshot())
	parent := filepath.Join(filepath.FromSlash("/home/user"), "Projekty")
	answer := ""
	service.attachPlatform(func(context.Context, string, string) (string, error) { return answer, nil }, nil)
	if err := service.Open("office", "remote"); err != nil {
		t.Fatal(err)
	}
	result, err := service.Materialize("art/model.blend")
	if err != nil || result.State != "cancelled" || len(daemon.materialized) != 0 {
		t.Fatalf("cancelled dialog: result=%+v err=%v calls=%d", result, err, len(daemon.materialized))
	}
	answer = parent
	if _, err := service.Materialize("art/model.blend"); err != nil {
		t.Fatal(err)
	}
	got := daemon.materialized[0]
	if got.LocalPath != filepath.Join(parent, "Projekt_ Atlas") || got.Path != "art/model.blend" {
		t.Fatalf("materialize payload = %+v", got)
	}
}

// Later paths join the existing copy without a dialog; the whole folder is
// offered only when a copy exists.
func TestLaterPathsAndFillNeedNoDialog(t *testing.T) {
	service, daemon := newTestHeadBrowser(headBrowserSnapshot())
	service.attachPlatform(func(context.Context, string, string) (string, error) {
		t.Fatal("picker shown for a repository that already has a copy")
		return "", nil
	}, nil)
	if err := service.Open("office", "sparse"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Materialize("docs"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Fill(); err != nil {
		t.Fatal(err)
	}
	if len(daemon.materialized) != 1 || daemon.materialized[0].LocalPath != "" || len(daemon.fills) != 1 {
		t.Fatalf("materialized=%+v fills=%d", daemon.materialized, len(daemon.fills))
	}

	remote, _ := newTestHeadBrowser(headBrowserSnapshot())
	if err := remote.Open("office", "remote"); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Fill(); err == nil {
		t.Fatal("fill offered without a copy")
	}
}

func TestHeadBrowserOpenLocalStaysInsideTheCopy(t *testing.T) {
	snapshot := headBrowserSnapshot()
	copyRoot := t.TempDir()
	snapshot.Repositories[1].LocalPath = copyRoot
	service, _ := newTestHeadBrowser(snapshot)
	var opened []string
	service.attachPlatform(nil, func(_ context.Context, path string) error {
		opened = append(opened, path)
		return nil
	})
	if err := service.Open("office", "sparse"); err != nil {
		t.Fatal(err)
	}
	if err := service.OpenLocal("art/model.blend"); err != nil {
		t.Fatal(err)
	}
	if err := service.OpenLocal("../../etc"); err == nil {
		t.Fatal("path outside the copy was opened")
	}
	want := filepath.Join(copyRoot, "art", "model.blend")
	if len(opened) != 1 || opened[0] != want {
		t.Fatalf("opened = %v, want %s", opened, want)
	}
}

// One kind of partial attachment per build (owner, 2026-09-28): where the
// daemon attaches partially as Explorer anchors, the first path makes the
// chosen folder an anchor instead of a plain sparse copy.
func TestFirstPathMakesAnAnchorWhereAnchorsAreThePartialMode(t *testing.T) {
	snapshot := headBrowserSnapshot()
	snapshot.Capabilities = append(snapshot.Capabilities, contract.CapRepoPartialAnchor, contract.CapRepoExplorerAnchor)
	service, daemon := newTestHeadBrowser(snapshot)
	parent := filepath.Join(filepath.FromSlash("/home/user"), "Kotwice")
	service.attachPlatform(func(context.Context, string, string) (string, error) { return parent, nil }, nil)
	if err := service.Open("office", "remote"); err != nil {
		t.Fatal(err)
	}
	result, err := service.Materialize("art/model.blend")
	if err != nil || result.OperationID != "anchor-op" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(daemon.materialized) != 0 || len(daemon.anchors) != 1 {
		t.Fatalf("sparse copies=%d anchors=%d", len(daemon.materialized), len(daemon.anchors))
	}
	if got := daemon.anchors[0]; got.ServerID != "office" || got.RepoID != "remote" || got.LocalPath != filepath.Join(parent, "Projekt_ Atlas") {
		t.Fatalf("anchor payload = %+v", got)
	}
}
