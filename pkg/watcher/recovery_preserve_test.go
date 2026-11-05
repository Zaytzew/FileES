package watcher

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPreservedFilesAcknowledgeOnlyConfirmedAbsence(t *testing.T) {
	wc := t.TempDir()
	s := publicationScanner(t, wc)
	publicationScan(t, s)
	for _, name := range []string{"preserved", "other"} {
		if err := os.WriteFile(filepath.Join(wc, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	events := publicationScan(t, s)
	want := errors.New("uncertain effect")
	if err := s.WithPreservedFilesMutation(t.Context(), []string{"preserved"}, func() error { return want }); !errors.Is(err, want) {
		t.Fatal(err)
	}
	for _, ev := range events {
		if s.EventAcknowledged(ev) {
			t.Fatal("failed operation acknowledged", ev)
		}
	}
	if err := s.WithPreservedFilesMutation(t.Context(), []string{"preserved"}, func() error {
		if s.scanMu.TryLock() {
			s.scanMu.Unlock()
			t.Fatal("scanner not fenced")
		}
		return os.Rename(filepath.Join(wc, "preserved"), filepath.Join(t.TempDir(), "original"))
	}); err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if s.EventAcknowledged(ev) != (ev.Rel == "preserved") {
			t.Fatal("unrelated event lost", ev)
		}
	}
	for _, ev := range publicationScan(t, s) {
		if ev.Rel == "preserved" {
			t.Fatal("preservation became a publishable deletion", ev)
		}
	}
	if err := os.WriteFile(filepath.Join(wc, "preserved"), []byte("new local file"), 0600); err != nil {
		t.Fatal(err)
	}
	fresh := publicationScan(t, s)
	if len(fresh) != 1 || fresh[0].Op != Added || s.EventAcknowledged(fresh[0]) {
		t.Fatal("later local file lost", fresh)
	}
}
