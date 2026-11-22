//go:build native_svn_probe

package commit

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"filees/pkg/client"
)

func TestCaseCollisionPublicationNativeSVN(t *testing.T) {
	helper := os.Getenv("FILEES_SVN_PROBE")
	if helper == "" {
		t.Fatal("FILEES_SVN_PROBE required")
	}
	testCaseCollisionPublication(t, client.New(client.Options{NativeSVNPath: helper,
		SvnPath: filepath.Join(t.TempDir(), "absent-cli"), Timeout: 10 * time.Second}))
}

func TestReviewCaseFoldedStandingConflictNativeSVN(t *testing.T) {
	helper := os.Getenv("FILEES_SVN_PROBE")
	if helper == "" {
		t.Fatal("FILEES_SVN_PROBE required")
	}
	testReviewCaseFoldedStandingConflict(t, client.New(client.Options{NativeSVNPath: helper,
		SvnPath: filepath.Join(t.TempDir(), "absent-cli"), Timeout: 10 * time.Second}))
}
