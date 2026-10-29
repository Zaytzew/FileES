package ipcserver

import (
	"testing"

	"filees/pkg/errcat"
)

func TestAnchorBatchPreservesIntegrityWaitingAndFailure(t *testing.T) {
	for _, key := range []errcat.Key{"sync.download_integrity_pending", "sync.download_integrity_held"} {
		fault := errcat.New(key, map[string]string{"path": "document.pdf"}, nil)
		code, message, hint := AnchorBatchFailure(fault, "download")
		if code != string(fault.Code) || message != string(key) || hint != string(fault.Hint) {
			t.Fatalf("lost classification: %s %s %s", code, message, hint)
		}
	}
}
