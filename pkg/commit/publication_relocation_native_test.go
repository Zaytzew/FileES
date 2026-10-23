package commit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"filees/internal/svnurl"
	"filees/internal/wcmove"
	"filees/pkg/client"
	"filees/pkg/watcher"
)

func TestPublicationRelocationNativeSVNRecoveryOnOtherVolume(t *testing.T) {
	helper, other := os.Getenv("FILEES_SVN_PROBE"), os.Getenv("FILEES_MOVE_OTHER_VOLUME")
	if helper == "" || other == "" {
		t.Skip("explicit native helper and disposable destination volume required")
	}
	root := t.TempDir()
	source := filepath.Join(root, "source")
	repo := filepath.Join(root, "repo")
	parent, err := os.MkdirTemp(other, "publication-relocation-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	target := filepath.Join(parent, "target")
	run := func(bin string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v %s", bin, args, err, out)
		}
		return string(out)
	}
	run("svnadmin", "create", repo)
	url := svnurl.File(repo)
	run("svn", "checkout", url, source)
	if err := os.WriteFile(filepath.Join(source, "tracked.txt"), []byte("base"), 0600); err != nil {
		t.Fatal(err)
	}
	run("svn", "add", filepath.Join(source, "tracked.txt"))
	run("svn", "commit", "-m", "disposable seed", source)
	for _, dir := range []string{filepath.Join(source, ".filees", "state"), filepath.Join(source, ".filees", "commit_cache")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cli := client.New(client.Options{NativeSVNPath: helper, Timeout: 20 * time.Second})
	newService := func(wc string) *Service {
		return &Service{Cli: cli, RepoURL: url, repoID: "relocation-native", wc: wc, RequireSVNMetadata: true, cachePath: filepath.Join(wc, ".filees", "commit_cache", "cache.json"), Rules: Rules{NewLatency: time.Nanosecond, MaxBatchFiles: 10}, staging: map[string]*stageItem{}}
	}
	s := newService(source)
	if err := os.WriteFile(filepath.Join(source, "tracked.txt"), []byte("unpublished generated payload"), 0600); err != nil {
		t.Fatal(err)
	}
	s.acceptEvent(watcher.Event{Path: filepath.Join(source, "tracked.txt"), Rel: "tracked.txt", Op: watcher.Modified, Type: watcher.EntryFile})
	in := &commitIntent{Schema: transactionSchema, ID: "6d618af0-b0f3-4818-9286-beb2077afaf4", RepoURL: url, RepoID: s.repoID, WC: source, Phase: "attempting", FirstRevision: 2, Paths: []string{"tracked.txt"}}
	if err := s.writeIntent(source, in); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, ".svn", "filees-native-writer-v1"), []byte("filees.native-writer/v1\n"+in.ID+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	proof, err := PublicationRelocationProof(source, source, target, s.repoID, url)
	if err != nil {
		t.Fatal(err)
	}
	m, err := wcmove.Open(filepath.Join(parent, "move.json"), source, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := RebindRelocatedPublication(source, target, s.repoID, url, proof); err != nil {
		t.Fatal(err)
	}
	if err := m.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	s = newService(target)
	s.loadCache()
	if len(s.staging) != 1 || !s.CommitRecoveryRequired() {
		t.Fatal("reopened state lost queue or HOLD")
	}
	plan, err := s.PlanCommitRecovery(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if plan.Choice != "retry_preserved_queue" || plan.HeadRevision != 1 {
		t.Fatal(plan)
	}
	if _, err := s.ApplyCommitRecovery(t.Context(), plan.PlanID, plan.Choice); err != nil {
		t.Fatal(err)
	}
	if len(s.staging) != 1 {
		t.Fatal("recovery consumed queue")
	}
	revision, err := s.RequestPublish(context.Background(), target, "disposable post-relocation publication")
	if err != nil || revision != 2 || len(s.staging) != 0 {
		t.Fatal(revision, err, len(s.staging))
	}
	if got := run("svn", "cat", url+"/tracked.txt"); got != "unpublished generated payload" {
		t.Fatal("wrong committed bytes", got)
	}
}
