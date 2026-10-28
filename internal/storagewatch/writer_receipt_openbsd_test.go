//go:build openbsd

package storagewatch

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestWriterReceiptSurvivesRestrictedNamespace(t *testing.T) {
	if root := os.Getenv("FILEES_TEST_WRITER_RECEIPT_ROOT"); root != "" {
		g := Gate{Root: root}
		err := g.WithWriter(t.Context(), func() error {
			if err := unix.Unveil(root, "r"); err != nil {
				return err
			}
			return unix.UnveilBlock()
		})
		if err == nil || !strings.Contains(err.Error(), "writer completed; invalidation pending") {
			t.Fatalf("expected completed descriptor and refused path cleanup: %v", err)
		}
		return
	}
	g := Gate{Root: t.TempDir()}
	cmd := exec.Command(os.Args[0], "-test.run=^TestWriterReceiptSurvivesRestrictedNamespace$")
	cmd.Env = append(os.Environ(), "FILEES_TEST_WRITER_RECEIPT_ROOT="+g.Root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := g.WithExclusive(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, clean, err := g.ObservationStamp(); err != nil || !clean {
		t.Fatal(clean, err)
	}
}
