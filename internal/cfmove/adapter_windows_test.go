//go:build windows && !nocfapi

package cfmove

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"filees/internal/wcmove"
	"golang.org/x/sys/windows"
)

func fixture(t *testing.T) (*Adapter, string, string, string) {
	t.Helper()
	helper := os.Getenv("FILEES_CFAPI_MOVE_TEST_HELPER")
	if helper == "" {
		t.Skip("explicit disposable Cloud Files test opt-in required")
	}
	a, err := New(helper, "filees-move-fixture\x1frepo")
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	source := filepath.Join(base, "source")
	if err = os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err = a.PrepareRoot(t.Context(), source); err != nil {
		t.Fatal("register isolated source", err)
	}
	t.Cleanup(func() { _ = a.helperCall(context.Background(), "unregister", source) })
	target := filepath.Join(base, "destination")
	if other := os.Getenv("FILEES_MOVE_OTHER_VOLUME"); other != "" {
		parent, err := os.MkdirTemp(other, "cfapi-relocation-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = a.helperCall(context.Background(), "unregister", filepath.Join(parent, "destination"))
			_ = os.RemoveAll(parent)
		})
		target = filepath.Join(parent, "destination")
	}
	return a, source, target, filepath.Join(base, "journal.json")
}

func TestCloudMoveRetainsFullLocalPlaceholderAndStreams(t *testing.T) {
	a, source, target, journal := fixture(t)
	path := filepath.Join(source, "local.txt")
	if err := os.WriteFile(path, []byte("unpublished local edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+":retained", []byte("alternate stream"), 0600); err != nil {
		t.Fatal(err)
	}
	u, _ := windows.UTF16FromString("filees.local/v1")
	identity := make([]byte, len(u)*2)
	for i, v := range u {
		identity[i*2] = byte(v)
		identity[i*2+1] = byte(v >> 8)
	}
	h, err := open(path, windows.FILE_READ_ATTRIBUTES|windows.WRITE_DAC)
	if err != nil {
		t.Fatal(err)
	}
	hr, _, _ := convert.Call(uintptr(h), uintptr(unsafe.Pointer(&identity[0])), uintptr(len(identity)), 8, 0, 0)
	windows.CloseHandle(h)
	if err = hrError("fixture local convert", hr); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Lstat(path)
	before, _, err := a.Describe(t.Context(), path, st)
	if err != nil {
		t.Fatal("resident snapshot", err)
	}
	m, err := wcmove.OpenCloud(t.Context(), journal, source, target, a)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Prepare(t.Context()); err != nil {
		t.Fatal("move local", err)
	}
	st, _ = os.Lstat(filepath.Join(target, "local.txt"))
	after, _, err := a.Describe(t.Context(), filepath.Join(target, "local.txt"), st)
	if err != nil || after != before {
		t.Fatalf("local snapshot changed\nbefore=%s\nafter=%s err=%v", before, after, err)
	}
	if b, err := os.ReadFile(filepath.Join(target, "local.txt") + ":retained"); err != nil || string(b) != "alternate stream" {
		t.Fatal("ADS lost", string(b), err)
	}
	if err = m.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = a.helperCall(t.Context(), "unregister", target); err != nil {
		t.Fatal(err)
	}
}

func TestCloudMoveRemoteAndLocalWithoutProvider(t *testing.T) {
	a, source, target, journal := fixture(t)
	for _, d := range []string{".svn", ".filees", "local"} {
		if err := os.Mkdir(filepath.Join(source, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{".svn/wc.db", ".filees/state.json", "local/unpublished.txt"} {
		if err := os.WriteFile(filepath.Join(source, filepath.FromSlash(p)), []byte("retained local bytes"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	identity := append([]byte(nil), a.identity...)
	for _, m := range []metadata{{Identity: identity, Directory: true, Pin: 2}, {Identity: identity, Remote: true, Size: 1 << 40, Sync: 1, Pin: 2, Attributes: windows.FILE_ATTRIBUTE_READONLY}} {
		name := "remote-dir"
		if !m.Directory {
			name = filepath.Join("remote-dir", "remote.txt")
		}
		raw, _ := json.Marshal(m)
		if err := a.Copy(t.Context(), "", filepath.Join(source, name), string(raw)); err != nil {
			t.Fatal("seed", err)
		}
	}
	m, err := wcmove.OpenCloud(t.Context(), journal, source, target, a)
	if err != nil {
		t.Fatal("open", err)
	}
	if err = m.Prepare(t.Context()); err != nil {
		t.Fatal("prepare", err)
	}
	if err = a.ValidateRoot(t.Context(), target); err != nil {
		t.Fatal("target root", err)
	}
	h, err := open(filepath.Join(target, "remote-dir", "remote.txt"), windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		t.Fatal(err)
	}
	p, cloud, err := info(h)
	windows.CloseHandle(h)
	if err != nil || !cloud || p.OnDisk != 0 {
		t.Fatalf("remote content changed: %+v %v", p, err)
	}
	if b, err := os.ReadFile(filepath.Join(target, "local", "unpublished.txt")); err != nil || string(b) != "retained local bytes" {
		t.Fatalf("local bytes lost %q %v", b, err)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatal("source not retained by rename", err)
	}
	// Model restart after ready and durable lifecycle activation.
	m, err = wcmove.OpenCloud(t.Context(), journal, source, target, a)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Cleanup(t.Context()); err != nil {
		t.Fatal("cleanup", err)
	}
	if _, err := os.Stat(m.Retained); !os.IsNotExist(err) {
		t.Fatal("retained cleanup incomplete", err)
	}
	if err = a.helperCall(t.Context(), "unregister", target); err != nil {
		t.Fatal(err)
	}
}

func TestCloudMovePreservesChangedRetainedStream(t *testing.T) {
	a, source, target, journal := fixture(t)
	path := filepath.Join(source, "local.txt")
	if err := os.WriteFile(path, []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	u, _ := windows.UTF16FromString("filees.local/v1")
	identity := make([]byte, len(u)*2)
	for i, v := range u {
		identity[2*i] = byte(v)
		identity[2*i+1] = byte(v >> 8)
	}
	h, err := open(path, windows.FILE_READ_ATTRIBUTES|windows.WRITE_DAC)
	if err != nil {
		t.Fatal(err)
	}
	hr, _, _ := convert.Call(uintptr(h), uintptr(unsafe.Pointer(&identity[0])), uintptr(len(identity)), 8, 0, 0)
	windows.CloseHandle(h)
	if err = hrError("fixture convert", hr); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+":retained", []byte("original ADS"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := wcmove.OpenCloud(t.Context(), journal, source, target, a)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(m.Retained, "local.txt") + ":retained"
	if err = os.WriteFile(old, []byte("new local ADS"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = m.Cleanup(t.Context()); err == nil {
		t.Fatal("cleanup deleted changed stream")
	}
	if b, err := os.ReadFile(old); err != nil || string(b) != "new local ADS" {
		t.Fatal("retained ADS lost", err)
	}
	// Disposable test roots only: unregister before t.TempDir cleanup.
	_ = a.helperCall(t.Context(), "unregister", m.Retained)
	_ = a.helperCall(t.Context(), "unregister", target)
}

func TestCloudMoveRefusesRemoteAlternateStreamWithoutHydration(t *testing.T) {
	a, source, target, journal := fixture(t)
	m := metadata{Identity: a.identity, Remote: true, Size: 100000000, Sync: 1}
	raw, _ := json.Marshal(m)
	path := filepath.Join(source, "remote.txt")
	if err := a.Copy(t.Context(), "", path, string(raw)); err != nil {
		t.Fatal(err)
	}
	name, _ := windows.UTF16PtrFromString(path + ":local-note")
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.CREATE_NEW, windows.FILE_FLAG_OPEN_REPARSE_POINT|0x00100000, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(h), path+":local-note")
	_, err = f.Write([]byte("do not lose me"))
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err = a.Preflight(t.Context(), source); err == nil || !strings.Contains(err.Error(), "alternate streams") {
		t.Fatal("remote ADS accepted", err)
	}
	if _, err = wcmove.OpenCloud(t.Context(), journal, source, target, a); err == nil {
		t.Fatal("remote ADS move accepted")
	}
	h, err = open(path, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := info(h)
	windows.CloseHandle(h)
	if err != nil || p.OnDisk != 0 {
		t.Fatal("ADS refusal recalled primary content", err)
	}
}

func TestCloudMoveRejectsDifferentRoot(t *testing.T) {
	a, source, _, _ := fixture(t)
	other, err := New(a.helper, "different\x1frepo")
	if err != nil {
		t.Fatal(err)
	}
	if err = other.ValidateRoot(t.Context(), source); err == nil || !strings.Contains(err.Error(), "different") {
		t.Fatal("foreign identity accepted", err)
	}
}

type interruptedAdapter struct {
	*Adapter
	phase  string
	failed bool
}

func (a *interruptedAdapter) Copy(ctx context.Context, s, d, m string) error {
	err := a.Adapter.Copy(ctx, s, d, m)
	if err == nil && a.phase == "copy" && !a.failed {
		a.failed = true
		return errors.New("simulated interrupted copy receipt")
	}
	return err
}
func (a *interruptedAdapter) Finalize(ctx context.Context, p, m string) error {
	err := a.Adapter.Finalize(ctx, p, m)
	if err == nil && a.phase == "rename" && !a.failed {
		a.failed = true
		return errors.New("simulated interruption after placeholder rename")
	}
	return err
}
func (a *interruptedAdapter) RetireRoot(ctx context.Context, p string) error {
	err := a.Adapter.RetireRoot(ctx, p)
	if err == nil && a.phase == "retire" && !a.failed {
		a.failed = true
		return errors.New("simulated interruption after unregister")
	}
	return err
}

func TestCloudMoveResumesCopyRenameAndUnregister(t *testing.T) {
	for _, phase := range []string{"copy", "rename", "retire"} {
		t.Run(phase, func(t *testing.T) {
			a, source, target, journal := fixture(t)
			remote := metadata{Identity: a.identity, Remote: true, Size: 98765432, Sync: 1}
			raw, _ := json.Marshal(remote)
			if err := a.Copy(t.Context(), "", filepath.Join(source, "remote.txt"), string(raw)); err != nil {
				t.Fatal(err)
			}
			fault := &interruptedAdapter{Adapter: a, phase: phase}
			m, err := wcmove.OpenCloud(t.Context(), journal, source, target, fault)
			if err != nil {
				t.Fatal(err)
			}
			err = m.Prepare(t.Context())
			if phase == "retire" {
				if err != nil {
					t.Fatal(err)
				}
				err = m.Cleanup(t.Context())
			}
			if err == nil || !fault.failed {
				t.Fatal("fault not reached", err)
			}
			m, err = wcmove.OpenCloud(t.Context(), journal, source, target, a)
			if err != nil {
				t.Fatal("restart open", err)
			}
			if phase != "retire" {
				if err = m.Prepare(t.Context()); err != nil {
					t.Fatal("restart prepare", err)
				}
			}
			if err = m.Cleanup(t.Context()); err != nil {
				t.Fatal("restart cleanup", err)
			}
			h, err := open(filepath.Join(target, "remote.txt"), windows.FILE_READ_ATTRIBUTES)
			if err != nil {
				t.Fatal(err)
			}
			p, _, err := info(h)
			windows.CloseHandle(h)
			if err != nil || p.OnDisk != 0 {
				t.Fatal("resume hydrated remote", err)
			}
			if err = a.helperCall(t.Context(), "unregister", target); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCloudMoveRefusesPartiallyResidentFile(t *testing.T) {
	a, source, target, journal := fixture(t)
	path := filepath.Join(source, "partial.txt")
	if err := os.WriteFile(path, make([]byte, 16384), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := open(path, windows.GENERIC_READ|windows.WRITE_DAC)
	if err != nil {
		t.Fatal(err)
	}
	hr, _, _ := convert.Call(uintptr(h), uintptr(unsafe.Pointer(&a.identity[0])), uintptr(len(a.identity)), 1, 0, 0)
	if err = hrError("convert partial fixture", hr); err != nil {
		windows.CloseHandle(h)
		t.Fatal(err)
	}
	dehydrate := api.NewProc("CfDehydratePlaceholder")
	name, _ := windows.UTF16PtrFromString(source)
	callbacks := struct {
		Type     uint32
		_        uint32
		Callback uintptr
	}{Type: 0xffffffff}
	var connection int64
	hr, _, _ = api.NewProc("CfConnectSyncRoot").Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&callbacks)), 0, 0, uintptr(unsafe.Pointer(&connection)))
	if err = hrError("connect fixture provider", hr); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { api.NewProc("CfDisconnectSyncRoot").Call(uintptr(connection)) })
	hr, _, _ = api.NewProc("CfUpdateSyncProviderStatus").Call(uintptr(connection), 1)
	if err = hrError("fixture idle", hr); err != nil {
		t.Fatal(err)
	}
	hr, _, _ = dehydrate.Call(uintptr(h), 4096, 12288, 0, 0)
	windows.CloseHandle(h)
	if err = hrError("dehydrate fixture range", hr); err != nil {
		t.Fatal(err)
	}
	hr, _, _ = api.NewProc("CfDisconnectSyncRoot").Call(uintptr(connection))
	if err = hrError("disconnect fixture", hr); err != nil {
		t.Fatal(err)
	}
	h, err = open(path, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := info(h)
	windows.CloseHandle(h)
	if err != nil || p.OnDisk <= 0 || p.OnDisk >= 16384 {
		t.Fatalf("not a partial fixture %+v %v", p, err)
	}
	if err = a.Preflight(t.Context(), source); err == nil || !strings.Contains(err.Error(), "partially") {
		t.Fatal("partial preflight accepted", err)
	}
	if _, err = wcmove.OpenCloud(t.Context(), journal, source, target, a); err == nil {
		t.Fatal("partial transfer accepted")
	}
	if _, err = os.Stat(journal); !os.IsNotExist(err) {
		t.Fatal("partial refusal persisted transfer manifest", err)
	}
	h, err = open(path, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		t.Fatal(err)
	}
	after, _, err := info(h)
	windows.CloseHandle(h)
	if err != nil || after.OnDisk != p.OnDisk {
		t.Fatal("partial refusal hydrated file", err)
	}
}
