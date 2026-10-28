package storagewatch

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"filees/internal/durable"
)

const writerHeader = "filees.capacity-writer/v2\n"
const writerACKOffset = len(writerHeader) + 65
const writerRecordSize = writerACKOffset + 65

type writerReceipt struct {
	file    *os.File
	path    string
	pending []byte
	parent  os.FileInfo
}

func newWriterRecord() ([]byte, error) {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	return []byte(writerHeader + hex.EncodeToString(nonce[:]) + "\n" + strings.Repeat("-", 64) + "\n"), nil
}

func writerACK(name string, pending []byte) string {
	sum := sha256.Sum256(append([]byte(name+"\x00"), pending[:writerACKOffset]...))
	return hex.EncodeToString(sum[:])
}

func (w *writerReceipt) acknowledge() error {
	info, err := w.file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !privatePolicyMode(info.Mode()) || !writerIdentitySafe(info, w.parent) {
		return ErrUnfinishedWriter
	}
	// Fixed-size slot allocated before effects; no pathname or new disk block.
	// Completion means returned/waited work, not business success.
	raw := make([]byte, writerRecordSize+1)
	n, err := w.file.ReadAt(raw, 0)
	if err != nil && err != io.EOF {
		return err
	}
	if n != writerRecordSize || !bytes.Equal(raw[:n], w.pending) {
		return ErrUnfinishedWriter
	}
	ack := writerACK(filepath.Base(w.path), w.pending)
	if _, err := w.file.WriteAt([]byte(ack), int64(writerACKOffset)); err != nil {
		return err
	}
	return w.file.Sync()
}

func readCompletedWriter(path string, parent os.FileInfo) (os.FileInfo, string, error) {
	i, err := os.Lstat(path)
	if err != nil {
		return nil, "", err
	}
	if !strings.HasPrefix(filepath.Base(path), "writer-") || !i.Mode().IsRegular() ||
		i.Size() != int64(writerRecordSize) || !privatePolicyMode(i.Mode()) || !writerIdentitySafe(i, parent) {
		return nil, "", ErrUnfinishedWriter
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(i, opened) {
		return nil, "", ErrUnfinishedWriter
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(writerRecordSize+1)))
	if err != nil {
		return nil, "", err
	}
	if len(raw) != writerRecordSize || string(raw[:len(writerHeader)]) != writerHeader ||
		raw[writerACKOffset-1] != '\n' || raw[len(raw)-1] != '\n' {
		return nil, "", ErrUnfinishedWriter
	}
	nonce := string(raw[len(writerHeader) : writerACKOffset-1])
	if decoded, err := hex.DecodeString(nonce); err != nil || hex.EncodeToString(decoded) != nonce {
		return nil, "", ErrUnfinishedWriter
	}
	if string(raw[writerACKOffset:len(raw)-1]) != writerACK(filepath.Base(path), raw) {
		return nil, "", ErrUnfinishedWriter
	}
	sum := sha256.Sum256(raw)
	return opened, hex.EncodeToString(sum[:]), nil
}

// Only under the real exclusive lease. Legacy/pending/torn/foreign entries
// are never recovery candidates, regardless of their age or PID.
func (g Gate) recoverCompletedWriters(parent os.FileInfo, entries []os.DirEntry) error {
	type entry struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
		info   os.FileInfo
	}
	items := make([]entry, 0, len(entries))
	for _, e := range entries {
		i, digest, err := readCompletedWriter(filepath.Join(g.writerDirectory(), e.Name()), parent)
		if err != nil {
			return fmt.Errorf("%w: unconfirmed or invalid marker %s (%d entries): %v", ErrUnfinishedWriter, e.Name(), len(entries), err)
		}
		items = append(items, entry{Name: e.Name(), SHA256: digest, info: i})
	}
	// Corrupt epoch metadata must not be silently replaced by recovery.
	if _, _, err := g.ObservationStamp(); err != nil {
		return err
	}
	if err := g.advanceObservationEpoch(); err != nil {
		return err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	epoch, err := readObservationEpoch(filepath.Join(g.observationDirectory(), observationEpochName))
	if err != nil {
		return err
	}
	raw, err := json.Marshal(struct {
		Schema   string    `json:"schema"`
		At       time.Time `json:"at"`
		Epoch    string    `json:"epoch"`
		Retiring []entry   `json:"retiring"`
	}{"filees.writer-retirement/v1", time.Now().UTC(), string(epoch), items})
	if err != nil {
		return err
	}
	// Bounded last retirement intent, NOT a claim every unlink succeeded.
	if err := g.writeWriterRetirement(raw); err != nil {
		return err
	}
	for _, item := range items {
		path := filepath.Join(g.writerDirectory(), item.Name)
		i, digest, err := readCompletedWriter(path, parent)
		if err != nil || !os.SameFile(item.info, i) || digest != item.SHA256 {
			return errors.Join(ErrUnfinishedWriter, err)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return durable.SyncDirectory(g.writerDirectory())
}

func (g Gate) writeWriterRetirement(raw []byte) error {
	dir := g.observationDirectory()
	f, err := os.CreateTemp(dir, ".writer-retirement-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = preservePolicyOwner(f, dir); err == nil {
		_, err = f.Write(raw)
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(dir, ".writer-retirement.json")); err != nil {
		return err
	}
	return durable.SyncDirectory(dir)
}
