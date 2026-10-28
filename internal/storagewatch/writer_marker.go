package storagewatch

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"filees/internal/durable"
)

var ErrUnfinishedWriter = errors.New("capacity writer did not acknowledge completion; administrator inspection required")

func (g Gate) writerDirectory() string {
	return filepath.Join(g.Root, "capacity-active-writers")
}

// A marker precedes operation effects and survives abrupt parent death. It
// does not contain client data, a PID or a secret. The monitor never infers
// completion from age/PID, nor deletes a marker to manufacture acknowledgement.
func (g Gate) beginWriter() (*writerReceipt, error) {
	dir := g.writerDirectory()
	if err := EnsurePrivateDirectory(dir, g.Root); err != nil {
		return nil, err
	}
	if err := EnsurePrivateDirectory(g.observationDirectory(), g.Root); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "writer-*")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	failed := func(err error) (*writerReceipt, error) {
		return nil, errors.Join(err, f.Close(), os.Remove(path))
	}
	if err := preservePolicyOwner(f, dir); err != nil {
		return failed(err)
	}
	parent, err := os.Lstat(dir)
	if err != nil {
		return failed(err)
	}
	raw, err := newWriterRecord()
	if err != nil {
		return failed(err)
	}
	if _, err := f.Write(raw); err != nil {
		return failed(err)
	}
	if err := f.Sync(); err != nil {
		return failed(err)
	}
	if err := durable.SyncDirectory(dir); err != nil {
		return failed(err)
	}
	return &writerReceipt{file: f, path: path, pending: raw, parent: parent}, nil
}

func (g Gate) finishWriter(w *writerReceipt) error {
	defer w.file.Close()
	if filepath.Dir(w.path) != g.writerDirectory() {
		return ErrUnfinishedWriter
	}
	// The retained descriptor remains usable after a narrower unveil.
	if err := w.acknowledge(); err != nil {
		return fmt.Errorf("writer completion %s: %w", filepath.Base(w.path), err)
	}
	// Persist invalidation even when the operation failed after partial
	// effects. Never remove its recovery marker if this acknowledgement fails.
	if err := g.advanceObservationEpoch(); err != nil {
		return fmt.Errorf("writer completed; invalidation pending %s: %w", filepath.Base(w.path), err)
	}
	opened, err := w.file.Stat()
	current, statErr := os.Lstat(w.path)
	if err != nil || statErr != nil || !os.SameFile(opened, current) {
		return errors.Join(ErrUnfinishedWriter, err, statErr)
	}
	if err := w.file.Close(); err != nil {
		return err
	}
	if err := os.Remove(w.path); err != nil {
		return err
	}
	return durable.SyncDirectory(g.writerDirectory())
}

// The exclusive lease proves all cooperative parents are done. Persistent
// markers additionally prevent an orphan child from becoming a false success.
// An unknown entry fails closed too; recovery is an operator decision.
func (g Gate) requireFinishedWriters() error {
	dir := g.writerDirectory()
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil // legacy server, before any admitted guarded operation
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !privatePolicyMode(info.Mode()) {
		return ErrUnfinishedWriter
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		f.Close()
		return errors.Join(ErrUnfinishedWriter, err)
	}
	entries, err := f.ReadDir(4097)
	closeErr := f.Close()
	if (err != nil && err != io.EOF) || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if len(entries) > 4096 {
		return fmt.Errorf("%w: marker inventory exceeds 4096", ErrUnfinishedWriter)
	}
	if len(entries) > 0 {
		return g.recoverCompletedWriters(info, entries)
	}
	return nil
}
