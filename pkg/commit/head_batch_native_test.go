package commit

import (
	"context"
	"filees/internal/svnurl"
	"filees/pkg/client"
	"filees/pkg/talk"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type countedPollReader struct {
	client.Client
	equal              bool
	combined, separate int
}

func (r *countedPollReader) InspectWriterAtHead(context.Context, string, string, string, int64) (string, bool, error) {
	r.combined++
	return "", r.equal, nil
}
func (r *countedPollReader) BoundWorkingRevision(context.Context, string, string, string) (int64, error) {
	r.separate++
	return 1, nil
}

func TestIdleEqualityIsOnePollOnly(t *testing.T) {
	s, _, _, wc := transactionFixture(t)
	s.staging = map[string]*stageItem{}
	r := &countedPollReader{equal: true}
	s.Cli = r
	o := HeadObservation{Revision: 1, UUID: "test", Current: func() bool { return true }}
	head := filepath.Join(wc, ".filees", "state", "head.rev")
	s.pollObserved(t.Context(), wc, head, &o)
	if r.combined != 1 || r.separate != 0 {
		t.Fatal(r)
	}
	r.equal = false
	s.pollObserved(t.Context(), wc, head, &o)
	if r.combined != 2 || r.separate != 1 {
		t.Fatal("old equality reused", r)
	}
}

func TestHeadBatchNativeRemoteChangeReachesWC(t *testing.T) {
	helper := os.Getenv("FILEES_SVN_PROBE")
	if helper == "" {
		t.Skip("set FILEES_SVN_PROBE to the installed test helper")
	}
	root := t.TempDir()
	repo, wc := filepath.Join(root, "repo"), filepath.Join(root, "wc")
	run := func(bin string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", bin, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("svnadmin", "create", repo)
	run("svn", "checkout", svnurl.File(repo), wc)
	repoURL := run("svn", "info", "--show-item", "url", wc)
	uuid := run("svn", "info", "--show-item", "repos-uuid", wc)
	if err := os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	run("svn", "mkdir", "-m", "external fixture", repoURL+"/external")
	cli := client.New(client.Options{NativeSVNPath: helper, Timeout: 10 * time.Second})
	n := 0
	s := &Service{Cli: cli, RepoURL: repoURL, wc: wc, Logger: talk.With("batch-native-test"), OnHeadObservation: func(int64) { n++ }}
	head := filepath.Join(wc, ".filees", "state", "head.rev")
	obs := HeadObservation{Revision: 1, UUID: "another-repository", Current: func() bool { return true }}
	s.pollObserved(t.Context(), wc, head, &obs)
	obs.UUID = uuid
	obs.Current = func() bool { return false }
	s.pollObserved(t.Context(), wc, head, &obs)
	if _, err := os.Stat(filepath.Join(wc, "external")); !os.IsNotExist(err) || n != 0 {
		t.Fatal("stale or mismatched proof triggered pull")
	}
	obs.Current = func() bool { return true }
	s.pollObserved(t.Context(), wc, head, &obs)
	if _, err := os.Stat(filepath.Join(wc, "external")); err != nil || n != 1 {
		t.Fatal("real commit not received", err, n)
	}
}
