//go:build windows

package wcmove

import (
	"golang.org/x/sys/windows"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeCopyRetainsAlternateStreamAndLongUnicodePath(t *testing.T) {
	j, s, d := fixture(t)
	rel := filepath.Join(strings.Repeat("deep", 35), strings.Repeat("path", 25), "Łódź-東京.txt")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(s, rel)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s, rel), []byte("main"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s, rel)+":owner-stream", []byte("keep alternate bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(j, s, d)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b, e := os.ReadFile(filepath.Join(d, rel) + ":owner-stream"); e != nil || string(b) != "keep alternate bytes" {
		t.Fatalf("ADS=%q err=%v", b, e)
	}
	if err = m.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestOfflineFileIsRefusedWithoutHydration(t *testing.T) {
	j, s, d := fixture(t)
	p, err := windows.UTF16PtrFromString(filepath.Join(s, "Łódź.txt"))
	if err != nil {
		t.Fatal(err)
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		t.Fatal(err)
	}
	if err = windows.SetFileAttributes(p, attrs|windows.FILE_ATTRIBUTE_OFFLINE); err != nil {
		t.Fatal(err)
	}
	defer windows.SetFileAttributes(p, attrs)
	if _, err = Open(j, s, d); err == nil {
		t.Fatal("offline file entered ordinary copy")
	}
}
