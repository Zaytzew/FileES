//go:build !windows

package updater

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filees/internal/serverinstall/manifest"
	"filees/internal/serverinstall/state"
)

func archivePreimagesFixture(t *testing.T) (*Runner, *manifest.Manifest, *manifest.Manifest, state.HistoryEntry) {
	t.Helper()
	r, previous, staged, _ := archiveBundleFixture(t)
	raw, _ := json.Marshal(previous)
	var candidate manifest.Manifest
	if err := json.Unmarshal(raw, &candidate); err != nil {
		t.Fatal(err)
	}
	candidate.ReleaseID, candidate.Sequence = "archive-next", previous.Sequence+1
	candidate.ArchiveFormats.PayloadSHA256, _ = candidate.ArchivePayloadSHA256()
	root := filepath.Join(r.Config.BackupDir, "isolated-pre-images")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	entry := state.HistoryEntry{PreviousRelease: previous.ReleaseID, ReleaseID: candidate.ReleaseID, InstalledAt: "2026-10-30T12:00:00Z", BackupDir: root}
	for _, sf := range staged {
		path := filepath.Join(root, cleanBackupRel(sf.Target))
		if err := copyFile(sf.StagePath, path, sf.Mode); err != nil {
			t.Fatal(err)
		}
		uid, gid := sf.Ownership.UID, sf.Ownership.GID
		entry.Files = append(entry.Files, state.BackupFile{Target: sf.Target, BackupPath: path, Existed: true,
			SHA256Before: sf.SHA256, ModeBefore: formatMode(sf.Mode), UIDBefore: &uid, GIDBefore: &gid})
	}
	return r, previous, &candidate, entry
}

func TestArchivePreimagesJournalRoundTrip(t *testing.T) {
	r, previous, candidate, entry := archivePreimagesFixture(t)
	if err := r.verifyArchivePreimages(t.Context(), previous, candidate, entry); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveTransaction(r.Config.StateDir, &state.Transaction{Entry: entry}); err != nil {
		t.Fatal(err)
	}
	journal, err := state.LoadTransaction(r.Config.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	fresh := *r
	if err := fresh.verifyArchivePreimages(t.Context(), previous, candidate, journal.Entry); err != nil {
		t.Fatal(err)
	}
	// Validation is not a restore, a release, or a destructive consumption.
	if _, err := os.Stat(state.TransactionPath(r.Config.StateDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(entry.Files[0].BackupPath); err != nil {
		t.Fatal(err)
	}
	// A previous successful check is not a persistent permission to restore.
	if err := os.Remove(entry.Files[0].BackupPath); err != nil {
		t.Fatal(err)
	}
	if err := fresh.verifyArchivePreimages(t.Context(), previous, candidate, journal.Entry); err == nil {
		t.Fatal("retry trusted a historic check after loss of a backup")
	}
}

func TestArchivePreimagesRejectIncompleteOrChangedSet(t *testing.T) {
	for _, change := range []string{"missing", "duplicate", "unknown target", "wrong previous", "wrong next", "legacy", "platform", "format", "digest", "mode", "uid", "gid", "missing owner", "negative owner", "absent old", "missing bytes", "changed bytes", "changed bytes and journal hash", "backup mode", "outside root", "wrong backup path", "root alias", "public root", "file alias", "directory", "canceled"} {
		t.Run(change, func(t *testing.T) {
			r, previous, candidate, entry := archivePreimagesFixture(t)
			if err := r.verifyArchivePreimages(t.Context(), previous, candidate, entry); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			bf := &entry.Files[0]
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch change {
			case "missing":
				entry.Files = entry.Files[1:]
			case "duplicate":
				entry.Files = append(entry.Files, *bf)
			case "unknown target":
				bf.Target += "-unexpected"
			case "wrong previous":
				entry.PreviousRelease += "-wrong"
			case "wrong next":
				entry.ReleaseID += "-wrong"
			case "legacy":
				previous.ArchiveFormats = nil
			case "platform":
				r.Config.Platform = "linux-amd64"
			case "format":
				previous.ArchiveFormats.Runtime = "unknown"
			case "digest":
				previous.ArchiveFormats.PayloadSHA256 = strings.Repeat("0", 64)
			case "mode":
				bf.ModeBefore = "0777"
			case "uid":
				*bf.UIDBefore++
			case "gid":
				*bf.GIDBefore++
			case "missing owner":
				bf.UIDBefore = nil
			case "negative owner":
				*bf.GIDBefore = -1
			case "absent old":
				bf.Existed = false
			case "missing bytes":
				must(os.Remove(bf.BackupPath))
			case "changed bytes", "changed bytes and journal hash":
				must(os.Chmod(bf.BackupPath, 0600))
				must(os.WriteFile(bf.BackupPath, []byte("changed"), 0600))
				mode, _ := recordedBackupMode(*bf)
				must(os.Chmod(bf.BackupPath, mode))
				if change == "changed bytes and journal hash" {
					bf.SHA256Before, _, _ = fileSHA256(bf.BackupPath)
				}
			case "backup mode":
				must(os.Chmod(bf.BackupPath, 0777))
			case "outside root":
				r.Config.BackupDir = filepath.Join(t.TempDir(), "other")
			case "wrong backup path":
				bf.BackupPath = entry.Files[1].BackupPath
			case "root alias":
				must(os.Rename(entry.BackupDir, entry.BackupDir+"-saved"))
				must(os.Symlink(entry.BackupDir+"-saved", entry.BackupDir))
			case "public root":
				must(os.Chmod(entry.BackupDir, 0755))
			case "file alias", "directory":
				must(os.Remove(bf.BackupPath))
				if change == "file alias" {
					must(os.Symlink(entry.Files[1].BackupPath, bf.BackupPath))
				} else {
					must(os.Mkdir(bf.BackupPath, 0700))
				}
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			err := r.verifyArchivePreimages(ctx, previous, candidate, entry)
			if err == nil {
				t.Fatal("unsafe pre-images accepted")
			}
			if change == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}

func TestArchivePreimagesNewTargetAndResolvedAlias(t *testing.T) {
	r, previous, candidate, entry := archivePreimagesFixture(t)
	file := candidate.Files[0]
	file.Target = "{sbin_dir}/filees-new-test-only"
	file.Source = "bin/filees-new-test-only"
	candidate.Files = append(candidate.Files, file)
	candidate.ArchiveFormats.PayloadSHA256, _ = candidate.ArchivePayloadSHA256()
	if err := r.verifyArchivePreimages(t.Context(), previous, candidate, entry); err == nil {
		t.Fatal("missing new target accepted")
	}
	entry.Files = append(entry.Files, state.BackupFile{Target: manifest.ResolveTarget(r.dirs(), file.Target)})
	if err := r.verifyArchivePreimages(t.Context(), previous, candidate, entry); err != nil {
		t.Fatal(err)
	}
	entry.Files[len(entry.Files)-1].SHA256Before = file.SHA256
	if err := r.verifyArchivePreimages(t.Context(), previous, candidate, entry); err == nil {
		t.Fatal("contradictory absence accepted")
	}
	entry.Files[len(entry.Files)-1].SHA256Before = ""
	r.Config.SbinDir = filepath.Join(r.Config.LibexecDir, "filees")
	if err := r.verifyArchivePreimages(t.Context(), previous, candidate, entry); err == nil {
		t.Fatal("resolved target alias accepted")
	}
}

// Deterministic cancellation between read chunks, without timing assumptions.
type archiveReadCancelContext struct {
	context.Context
	checks int
}

func (c *archiveReadCancelContext) Err() error {
	c.checks++
	if c.checks >= 3 {
		return context.Canceled
	}
	return nil
}

func TestArchiveBackupHashCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large-backup")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 1<<20)), 0600); err != nil {
		t.Fatal(err)
	}
	digest, _, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &archiveReadCancelContext{Context: t.Context()}
	if err := verifyArchiveBackupBytes(ctx, path, digest, 0600); !errors.Is(err, context.Canceled) {
		t.Fatal("hash did not honor cancellation between chunks", err)
	}
	if err := verifyArchiveBackupBytes(t.Context(), path, digest, 0600); err != nil {
		t.Fatal("cancellation damaged backup", err)
	}
}
