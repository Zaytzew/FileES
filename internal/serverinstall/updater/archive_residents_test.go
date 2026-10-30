//go:build linux || openbsd

package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filees/internal/storagewatch"
	"filees/public-shares/storage"
	"github.com/google/uuid"
)

func TestArchiveResidentRootsRequireLiveExclusion(t *testing.T) {
	_, p := archiveInstallerFixture(t)
	gate := storagewatch.Gate{Root: p.Activation.Root}
	binding := storagewatch.InstallationBinding{OperationID: uuid.NewString(), PreviousManifest: strings.Repeat("a", 64), CandidateManifest: strings.Repeat("b", 64)}
	roots := []string{t.TempDir(), t.TempDir()}
	for _, root := range roots {
		if err := os.Chmod(root, 0700); err != nil {
			t.Fatal(err)
		}
	}
	called := false
	inspect := func() error {
		called = true
		for _, root := range roots {
			if owner, err := storage.Own(root); err == nil {
				owner.Close()
				t.Fatal("resident started during inspection")
			}
		}
		return nil
	}
	if err := withArchiveResidentRootsStopped(t.Context(), gate, binding, roots, inspect); err == nil || called {
		t.Fatal("accepted without durable stop")
	}
	if err := gate.RequestInstallationStop(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	live, err := storage.Own(roots[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := withArchiveResidentRootsStopped(t.Context(), gate, binding, roots, inspect); err == nil || called {
		t.Fatal("accepted busy resident")
	}
	// Partial acquisition must unwind without removing stable lock files.
	first, err := storage.Own(roots[0])
	if err != nil {
		t.Fatal("partial failure leaked first lease", err)
	}
	first.Close()
	live.Close()
	for range 2 {
		if err := withArchiveResidentRootsStopped(t.Context(), gate, binding, roots, inspect); err != nil {
			t.Fatal(err)
		}
	}
	if !called {
		t.Fatal("no inspection")
	}
	if err := gate.CheckInstallationAdmission(); !errors.Is(err, storagewatch.ErrInstallationStopped) {
		t.Fatal("stop was opened", err)
	}
	wrong := binding
	wrong.CandidateManifest = strings.Repeat("c", 64)
	called = false
	if err := withArchiveResidentRootsStopped(t.Context(), gate, wrong, roots, inspect); err == nil || called {
		t.Fatal("accepted different operation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := withArchiveResidentRootsStopped(ctx, gate, binding, roots, inspect); !errors.Is(err, context.Canceled) || called {
		t.Fatal("accepted cancellation", err)
	}
	failure := errors.New("fixture inspection failure")
	if err := withArchiveResidentRootsStopped(t.Context(), gate, binding, roots, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	for _, root := range roots {
		owner, err := storage.Own(root)
		if err != nil {
			t.Fatal("failure leaked lease", err)
		}
		owner.Close()
	}
}

func TestArchiveResidentRootsRejectUnsafeSets(t *testing.T) {
	_, p := archiveInstallerFixture(t)
	gate := storagewatch.Gate{Root: p.Activation.Root}
	b := storagewatch.InstallationBinding{OperationID: uuid.NewString(), PreviousManifest: strings.Repeat("a", 64), CandidateManifest: strings.Repeat("b", 64)}
	if err := gate.RequestInstallationStop(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(root, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	public := t.TempDir()
	if err := os.Chmod(public, 0755); err != nil {
		t.Fatal(err)
	}
	for name, roots := range map[string][]string{
		"empty": nil, "relative": {"relative"}, "root": {"/"},
		"duplicate": {root, root}, "alias": {alias},
		"parent alias": {filepath.Join(alias, "child")},
		"missing":      {filepath.Join(root, "missing")}, "public": {public},
	} {
		t.Run(name, func(t *testing.T) {
			if err := withArchiveResidentRootsStopped(t.Context(), gate, b, roots, func() error { t.Fatal("unsafe inspection"); return nil }); err == nil {
				t.Fatal("unsafe set accepted")
			}
		})
	}
	if err := withArchiveResidentRootsStopped(t.Context(), gate, b, []string{root}, nil); err == nil {
		t.Fatal("nil inspection accepted")
	}
	// Replace the configured directory while the handle still names the old one.
	moved := filepath.Join(t.TempDir(), "old")
	if err := withArchiveResidentRootsStopped(t.Context(), gate, b, []string{root}, func() error {
		if err := os.Rename(root, moved); err != nil {
			return err
		}
		return os.Mkdir(root, 0700)
	}); err == nil {
		t.Fatal("root replacement accepted")
	}
	// Test fixture cleanup owns both private directories.
}
