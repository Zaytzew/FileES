//go:build windows && !nocfapi

package main

import (
	"filees/pkg/localrepo"
	"os"
	"path/filepath"
	"testing"
)

func TestRecoveryPreservationPreviewPinsFullSelectionAndPendingRequest(t *testing.T) {
	s := anchorRecoverySelection{Operation: "op", Server: "server", Repo: "repo", URL: "url", WC: "wc", UUID: "uuid", Root: anchorReleaseFileID{1, 2}, Revision: 3,
		Files: []anchorRecoveryFile{{FileID: "1:4", USN: "5"}}}
	s.Files[0].Node.Path = "file"
	s.Files[0].Node.Size = 6
	first, err := recoverySelectionPreview(s)
	if err != nil {
		t.Fatal(err)
	}
	if first.Files != 1 || first.Bytes != 6 || len(first.Fingerprint) != 64 {
		t.Fatal(first)
	}
	for _, change := range []func(*anchorRecoverySelection){
		func(s *anchorRecoverySelection) { s.Root.Index++ }, func(s *anchorRecoverySelection) { s.Operation = "other" },
		func(s *anchorRecoverySelection) { s.Revision++ }, func(s *anchorRecoverySelection) {
			s.Files = append([]anchorRecoveryFile(nil), s.Files...)
			s.Files[0].USN = "7"
		},
	} {
		next := s
		change(&next)
		p, err := recoverySelectionPreview(next)
		if err != nil || p.Fingerprint == first.Fingerprint {
			t.Fatal("unbound plan", p, err)
		}
	}
	s.Pending = &anchorRecoveryPreservation{Fingerprint: first.Fingerprint, Records: []anchorReleaseRecord{{Size: 6}}}
	s.Revision = 9
	p, err := recoverySelectionPreview(s)
	if err != nil || p.Fingerprint != first.Fingerprint || p.Files != 1 {
		t.Fatal("pending request cannot resume", p, err)
	}
}

func TestRecoveryPreservationRejectsCorruptOrForeignRequest(t *testing.T) {
	wc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	r := localrepo.Record{LocalPath: wc, OperationID: "op"}
	if p, err := readRecoveryPreservation(t.Context(), r, anchorReleaseFileID{1, 2}); err != nil || p != nil {
		t.Fatal(p, err)
	}
	for _, raw := range []string{"invalid", `{"Schema":"filees.recovery-preserve/v1","Operation":"foreign"}`} {
		if err := os.WriteFile(recoveryPreservePath(wc), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readRecoveryPreservation(t.Context(), r, anchorReleaseFileID{1, 2}); err == nil {
			t.Fatal("corrupt or foreign request accepted")
		}
	}
}
