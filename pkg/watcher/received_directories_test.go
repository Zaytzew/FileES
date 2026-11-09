package watcher

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReceivedDirectoriesAcknowledgeOnlySelectedDirectories(t *testing.T) {
	wc := t.TempDir()
	s := publicationScanner(t, wc)
	publicationScan(t, s)
	if err := os.Mkdir(filepath.Join(wc, "received"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wc, "other"), []byte("real local file"), 0600); err != nil {
		t.Fatal(err)
	}
	events := publicationScan(t, s)
	want := errors.New("uncertain metadata ACK")
	if err := s.WithReceivedDirectoriesMutation(t.Context(), []string{"received"}, func() error { return want }); !errors.Is(err, want) {
		t.Fatal(err)
	}
	for _, ev := range events {
		if s.EventAcknowledged(ev) {
			t.Fatal("failed operation acknowledged", ev)
		}
	}
	if err := s.WithReceivedDirectoriesMutation(t.Context(), []string{"received", "gone"}, func() error {
		if s.scanMu.TryLock() {
			s.scanMu.Unlock()
			t.Fatal("scanner not fenced")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if s.EventAcknowledged(ev) != (ev.Rel == "received") {
			t.Fatal("wrong acknowledgement", ev)
		}
	}
	if err := s.WithReceivedDirectoriesMutation(t.Context(), []string{"other"}, func() error { t.Fatal("file admitted"); return nil }); err == nil {
		t.Fatal("file accepted")
	}
	if err := os.WriteFile(filepath.Join(wc, "received", "new"), []byte("later work"), 0600); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range publicationScan(t, s) {
		if ev.Rel == "received/new" {
			found = true
			if s.EventAcknowledged(ev) {
				t.Fatal("later file acknowledged")
			}
		}
	}
	if !found {
		t.Fatal("later file lost")
	}
}

func TestReceivedDirectoriesRefuseChangedObservation(t *testing.T) {
	wc := t.TempDir()
	s := publicationScanner(t, wc)
	publicationScan(t, s)
	if err := os.Mkdir(filepath.Join(wc, "received"), 0700); err != nil {
		t.Fatal(err)
	}
	events := publicationScan(t, s)
	err := s.WithReceivedDirectoriesMutation(t.Context(), []string{"received"}, func() error {
		return os.Rename(filepath.Join(wc, "received"), filepath.Join(wc, "moved"))
	})
	if err == nil {
		t.Fatal("changed directory acknowledged")
	}
	for _, ev := range events {
		if s.EventAcknowledged(ev) {
			t.Fatal("changed event erased")
		}
	}
}
