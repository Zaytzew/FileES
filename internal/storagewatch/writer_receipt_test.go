package storagewatch

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func completedReceipt(t *testing.T, g Gate) *writerReceipt {
	t.Helper()
	w, err := g.beginWriter()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.file.Close() })
	if err := w.acknowledge(); err != nil {
		t.Fatal(err)
	}
	if err := w.file.Close(); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestWriterReceiptLostCleanupInvalidatesAndRecovers(t *testing.T) {
	g := Gate{Root: t.TempDir()}
	w := completedReceipt(t, g)
	before, clean, err := g.ObservationStamp()
	if err != nil || clean {
		t.Fatal(clean, err)
	}
	// New process; no retained descriptor required to retire a durable ACK.
	g = Gate{Root: g.Root}
	if err := g.requireFinishedWriters(); err != nil {
		t.Fatal(err)
	}
	after, clean, err := g.ObservationStamp()
	if err != nil || !clean || after == before {
		t.Fatal(clean, err)
	}
	if _, err := os.Lstat(w.path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(g.observationDirectory(), ".writer-retirement.json"))
	if err != nil || !strings.Contains(string(raw), filepath.Base(w.path)) {
		t.Fatal(string(raw), err)
	}
	if err := g.requireFinishedWriters(); err != nil {
		t.Fatal(err)
	}
}

func TestWriterReceiptRejectsUnprovenBatch(t *testing.T) {
	for _, kind := range []string{"pending", "legacy", "torn", "renamed", "extra", "foreign"} {
		t.Run(kind, func(t *testing.T) {
			g := Gate{Root: t.TempDir()}
			good := completedReceipt(t, g)
			bad, err := g.beginWriter()
			if err != nil {
				t.Fatal(err)
			}
			defer bad.file.Close()
			if kind != "pending" {
				if err := bad.acknowledge(); err != nil {
					t.Fatal(err)
				}
			}
			bad.file.Close()
			switch kind {
			case "legacy":
				err = os.WriteFile(bad.path, []byte("filees.capacity-writer/v1\n"), 0600)
			case "torn":
				raw, _ := os.ReadFile(bad.path)
				raw[writerACKOffset] = '-'
				err = os.WriteFile(bad.path, raw, 0600)
			case "renamed":
				err = os.Rename(bad.path, bad.path+"-moved")
			case "extra":
				f, e := os.OpenFile(bad.path, os.O_APPEND|os.O_WRONLY, 0)
				if e != nil {
					t.Fatal(e)
				}
				_, err = f.WriteString("x")
				f.Close()
			case "foreign":
				err = os.Mkdir(filepath.Join(g.writerDirectory(), "unknown"), 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := g.requireFinishedWriters(); !errors.Is(err, ErrUnfinishedWriter) {
				t.Fatal(err)
			}
			if _, err := os.Lstat(good.path); err != nil {
				t.Fatal("partial preflight deleted proven marker", err)
			}
		})
	}
}

func TestWriterReceiptRecoveryPersistenceFailureRetainsEvidence(t *testing.T) {
	for _, name := range []string{observationEpochName, ".writer-retirement.json"} {
		t.Run(name, func(t *testing.T) {
			g := Gate{Root: t.TempDir()}
			w := completedReceipt(t, g)
			blocker := filepath.Join(g.observationDirectory(), name)
			if err := os.Mkdir(blocker, 0700); err != nil {
				t.Fatal(err)
			}
			if err := g.requireFinishedWriters(); err == nil {
				t.Fatal("accepted invalid persistence")
			}
			if _, err := os.Lstat(w.path); err != nil {
				t.Fatal("lost evidence", err)
			}
			if err := os.Remove(blocker); err != nil {
				t.Fatal(err)
			}
			if err := g.requireFinishedWriters(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWriterReceiptFailedEpochStillHasDurableCompletion(t *testing.T) {
	g := Gate{Root: t.TempDir()}
	w, err := g.beginWriter()
	if err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(g.observationDirectory(), observationEpochName)
	if err := os.Mkdir(blocker, 0700); err != nil {
		t.Fatal(err)
	}
	if err := g.finishWriter(w); err == nil {
		t.Fatal("accepted invalid epoch")
	}
	parent, _ := os.Stat(g.writerDirectory())
	if _, _, err := readCompletedWriter(w.path, parent); err != nil {
		t.Fatal("lost completion", err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := g.requireFinishedWriters(); err != nil {
		t.Fatal(err)
	}
}

func TestWriterReceiptBatchIsBoundedAndDoesNotKeepDescriptors(t *testing.T) {
	g := Gate{Root: t.TempDir()}
	for i := 0; i < 160; i++ {
		completedReceipt(t, g)
	}
	if err := g.requireFinishedWriters(); err != nil {
		t.Fatal(err)
	}
	if _, clean, err := g.ObservationStamp(); err != nil || !clean {
		t.Fatal(clean, err)
	}
}
