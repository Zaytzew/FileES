package client

import (
	"strings"
	"testing"
)

func TestEmptyIncomingDirectoryRequiresNative(t *testing.T) {
	c := New(Options{}).(*execClient)
	err := c.ReconcileEmptyIncomingDirectory(t.Context(), t.TempDir(), "svn://host/repo", "old", 3)
	if err == nil || !strings.Contains(err.Error(), "requires native") {
		t.Fatal(err)
	}
}
