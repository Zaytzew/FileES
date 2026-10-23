package wcmove

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func fixture(t *testing.T) (string, string, string) {
	t.Helper()
	base := t.TempDir()
	src := filepath.Join(base, "source")
	dst := filepath.Join(base, "other", "target")
	for _, p := range []string{filepath.Join(src, ".svn"), filepath.Join(src, ".filees"), filepath.Dir(dst)} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for p, v := range map[string]string{".svn/wc.db": "fixture database", ".filees/cache.json": "queued local edits", "Łódź.txt": "unpublished bytes"} {
		if err := os.WriteFile(filepath.Join(src, filepath.FromSlash(p)), []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(base, "private", "move.json"), src, dst
}

func TestPrepareRetainsSourceUntilExplicitCleanup(t *testing.T) {
	j, s, d := fixture(t)
	m, err := Open(j, s, d)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(m.Retained); err != nil {
		t.Fatal("source not retained", err)
	}
	for _, p := range []string{".svn/wc.db", ".filees/cache.json", "Łódź.txt"} {
		if _, err = os.Stat(filepath.Join(d, filepath.FromSlash(p))); err != nil {
			t.Fatal(err)
		}
	}
	m, err = Open(j, s, d)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Prepare(t.Context()); err != nil {
		t.Fatal("resume ready", err)
	}
	if err = m.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(m.Retained); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("retained source not cleaned", err)
	}
	if err = m.Cleanup(t.Context()); err != nil {
		t.Fatal("idempotent cleanup", err)
	}
}

func TestCanceledCopyResumesAndNeverPublishesPartialTarget(t *testing.T) {
	j, s, d := fixture(t)
	m, err := Open(j, s, d)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = m.Prepare(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = os.Stat(d); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial target exposed", err)
	}
	if _, err = os.Stat(s); err != nil {
		t.Fatal("source lost", err)
	}
	m, err = Open(j, s, d)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestForeignTargetAndSourceChangesArePreserved(t *testing.T) {
	for _, kind := range []string{"target", "source", "retained"} {
		t.Run(kind, func(t *testing.T) {
			j, s, d := fixture(t)
			m, err := Open(j, s, d)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "target" {
				if err = os.Mkdir(d, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "source" {
				if err = os.WriteFile(filepath.Join(s, "Łódź.txt"), []byte("later edits"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "retained" {
				if err = m.Prepare(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(m.Retained, "new.txt"), []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
				err = m.Cleanup(t.Context())
			} else {
				err = m.Prepare(t.Context())
			}
			if err == nil {
				t.Fatal("unsafe tree accepted")
			}
			root := s
			if kind == "retained" {
				root = m.Retained
			}
			if _, err = os.Stat(root); err != nil {
				t.Fatal("source removed", err)
			}
		})
	}
}

func TestRejectsOverlappingAndRootPaths(t *testing.T) {
	j, s, _ := fixture(t)
	for _, d := range []string{s, filepath.Join(s, "nested"), filepath.Dir(filepath.VolumeName(s) + string(filepath.Separator))} {
		if _, err := Open(j, s, d); err == nil {
			t.Fatal("accepted", d)
		}
	}
}

func TestRestartAtEveryFilesystemBoundary(t *testing.T) {
	for _, phase := range []string{"file", "retained", "target", "deleted"} {
		t.Run(phase, func(t *testing.T) {
			j, s, d := fixture(t)
			m, err := Open(j, s, d)
			if err != nil {
				t.Fatal(err)
			}
			stop := errors.New("simulated process exit")
			m.checkpoint = func(got string) error {
				if got == phase {
					return stop
				}
				return nil
			}
			if phase == "deleted" {
				if err = m.Prepare(t.Context()); err != nil {
					t.Fatal(err)
				}
				err = m.Cleanup(t.Context())
			} else {
				err = m.Prepare(t.Context())
			}
			if !errors.Is(err, stop) {
				t.Fatalf("did not hit %s: %v", phase, err)
			}
			m, err = Open(j, s, d)
			if err != nil {
				t.Fatal(err)
			}
			if phase != "deleted" {
				if err = m.Prepare(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if err = m.Cleanup(t.Context()); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(filepath.Join(d, "Łódź.txt")); err != nil || string(b) != "unpublished bytes" {
				t.Fatal(string(b), err)
			}
		})
	}
}

func TestPartialCopyAndReadOnlyPristine(t *testing.T) {
	j, s, d := fixture(t)
	pristine := filepath.Join(s, ".svn", "pristine")
	if err := os.WriteFile(pristine, []byte("base"), 0444); err != nil {
		t.Fatal(err)
	}
	m, err := Open(j, s, d)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(m.Stage+".part", []byte("incomplete after ENOSPC"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = m.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestCorruptedStagedFileIsNeverUsed(t *testing.T) {
	j, s, d := fixture(t)
	m, err := Open(j, s, d)
	if err != nil {
		t.Fatal(err)
	}
	m.checkpoint = func(p string) error {
		if p == "file" {
			return context.Canceled
		}
		return nil
	}
	if err = m.Prepare(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	path := filepath.Join(m.Stage, ".filees", "cache.json")
	if err = os.WriteFile(path, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err = Open(j, s, d)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Prepare(t.Context()); err == nil {
		t.Fatal("corrupted staging accepted")
	}
	if _, err = os.Stat(s); err != nil {
		t.Fatal(err)
	}
}

func TestCapacityRefusalAndRetry(t *testing.T) {
	j, s, d := fixture(t)
	m, err := Open(j, s, d)
	if err != nil {
		t.Fatal(err)
	}
	m.available = func(string) (int64, error) { return 1, nil }
	if err = m.Prepare(t.Context()); err == nil {
		t.Fatal("accepted insufficient space")
	}
	if _, err = os.Stat(s); err != nil {
		t.Fatal("capacity refusal touched source", err)
	}
	if _, err = os.Stat(d); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("capacity refusal exposed target", err)
	}
	m.available = nil
	if err = m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestCopyFailureLeavesSourceAndResumesPartialFile(t *testing.T) {
	for _, failure := range []error{os.ErrPermission, errors.New("ENOSPC during copy"), context.Canceled} {
		t.Run(failure.Error(), func(t *testing.T) {
			j, s, d := fixture(t)
			m, err := Open(j, s, d)
			if err != nil {
				t.Fatal(err)
			}
			m.copy = func(_ context.Context, _, dst string, _ fs.FileMode) error {
				if err := os.WriteFile(dst, []byte("partial"), 0600); err != nil {
					return err
				}
				return failure
			}
			if err = m.Prepare(t.Context()); !errors.Is(err, failure) {
				t.Fatal(err)
			}
			if _, err = os.Stat(s); err != nil {
				t.Fatal(err)
			}
			if _, err = os.Stat(d); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("partial destination exposed", err)
			}
			m, err = Open(j, s, d)
			if err != nil {
				t.Fatal(err)
			}
			if err = m.Prepare(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err = m.Cleanup(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
