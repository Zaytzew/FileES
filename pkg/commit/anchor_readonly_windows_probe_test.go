//go:build windows && native_cfapi_probe && !nocfapi

package commit

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filees/pkg/activity"
	"filees/pkg/client"
	"filees/pkg/cloudfiles"
	"filees/pkg/errcat"
	"filees/pkg/errmap"
	"filees/pkg/watcher"
)

// The SVN adapter reports the metadata adoption which the coordinator owns.
// It must never be asked to list, adopt, or publish the user's ordinary read.
type readOnlyAdoptionClient struct{ *stagingClient }

func (*readOnlyAdoptionClient) HistoryList(context.Context, string, int64) ([]client.HistoryEntry, error) {
	return nil, errors.New("unexpected listing during read-only reconciliation")
}
func (*readOnlyAdoptionClient) UpdateAdoptPathDepth(context.Context, string, string, int64, string) (string, error) {
	return "", errors.New("unexpected adoption during read-only reconciliation")
}
func (*readOnlyAdoptionClient) UnschedulePlainAdds(context.Context, string, []string) error {
	return errors.New("unexpected unschedule during read-only reconciliation")
}

func TestAnchorReadOnlyDownloadWaitsForAdoptionWithoutPublicationError(t *testing.T) {
	helper := os.Getenv("FILEES_CFAPI")
	if !filepath.IsAbs(helper) {
		t.Fatal("FILEES_CFAPI must name the actual helper")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	wc := t.TempDir()
	const rel = "read-only.pdf"
	const revision = int64(25)
	body := bytes.Repeat([]byte("ordinary read without edits\n"), 4096)
	identity := fmt.Sprintf("filees.remote/v1:%d:%d:%s", revision, len(body), rel)
	source := filepath.Join(t.TempDir(), "source.bin")
	if err := os.WriteFile(source, body, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(input string, args ...string) []byte {
		t.Helper()
		command := exec.CommandContext(ctx, helper, args...)
		command.Stdin = strings.NewReader(input)
		out, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("CFAPI %v: %s %v", args, out, err)
		}
		return out
	}
	run("", "register", "--root", wc, "--identity", "read-only-download-fixture")
	t.Cleanup(func() {
		out, err := exec.Command(helper, "unregister", "--root", wc).CombinedOutput()
		if err != nil {
			t.Errorf("fixture unregister: %s %v", out, err)
		}
	})
	run(fmt.Sprintf("f\t%d\t%s\t%s\n", len(body), identity, rel), "placeholders", "--root", wc)
	command := exec.CommandContext(ctx, helper, "connect", "--root", wc)
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewScanner(output)
	if !reader.Scan() || !strings.Contains(reader.Text(), `"ok":true`) {
		t.Fatal("fixture provider did not connect")
	}
	var pipeMu sync.Mutex
	write := func(line string) {
		pipeMu.Lock()
		defer pipeMu.Unlock()
		_, _ = io.WriteString(input, line+"\n")
	}
	var fetches atomic.Int32
	replies := make(chan string, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for reader.Scan() {
			fields := strings.Split(reader.Text(), "\t")
			if len(fields) >= 5 && fields[0] == "fetch" {
				fetches.Add(1)
				write("ok\t" + fields[1] + "\t" + source)
			} else if len(fields) == 3 && fields[0] == "state-set" {
				replies <- fields[2]
			}
		}
	}()
	t.Cleanup(func() {
		_ = input.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = command.Process.Kill()
			<-done
		}
		_ = command.Wait()
	})
	type fixtureState struct {
		FileID string `json:"file_id"`
		USN    string `json:"usn"`
	}
	state := func() fixtureState {
		t.Helper()
		var answer struct {
			States []fixtureState `json:"states"`
		}
		raw := run(rel+"\n", "file-states", "--root", wc)
		if err := json.Unmarshal(raw, &answer); err != nil || len(answer.States) != 1 || answer.States[0].FileID == "" || answer.States[0].USN == "" {
			t.Fatalf("fixture metadata: %s %v", raw, err)
		}
		return answer.States[0]
	}
	cache := filepath.Join(wc, ".filees", "commit_cache", "cache.json")
	if err := os.MkdirAll(filepath.Dir(cache), 0700); err != nil {
		t.Fatal(err)
	}
	cli := &readOnlyAdoptionClient{&stagingClient{statuses: map[string]string{rel: "unversioned"}, revision: 25, commitOut: "Committed revision 26."}}
	feedPath := filepath.Join(wc, ".filees", "activity.json")
	feed, err := activity.Open(feedPath, 20)
	if err != nil {
		t.Fatal(err)
	}
	var journal bytes.Buffer
	var holds []bool
	newService := func() *Service {
		return &Service{Anchor: true, Cli: cli, RepoURL: "svn://fixture/repo", wc: wc, repoID: "fixture", Activity: feed,
			cachePath: cache, staging: map[string]*stageItem{}, Rules: Rules{MaxBatchFiles: 10},
			ErrSink: errmap.NewSink(&journal, "fixture"), OnPublicationHeld: func(v bool) { holds = append(holds, v) }}
	}
	s := newService()
	s.acceptEvent(watcher.Event{Path: filepath.Join(wc, rel), Rel: rel, Op: watcher.Added, Type: watcher.EntryFile})
	checkWait := func(s *Service, stage string) {
		t.Helper()
		failure := s.tryCommitMode(ctx, wc, true)
		entry := errmap.Classify(failure)
		if entry.Key != "sync.download_integrity_pending" || entry.Severity != errcat.SevInfo {
			t.Fatalf("%s became an error instead of waiting: %v", stage, failure)
		}
		s.recordCommitFailure("read-only fixture", failure)
		if cli.adds != 0 || cli.commits != 0 || len(s.staging) != 1 || len(holds) != 0 {
			t.Fatalf("%s changed publication state: adds=%d commits=%d pending=%d holds=%v", stage, cli.adds, cli.commits, len(s.staging), holds)
		}
		if entries := feed.List(); len(entries) != 1 || entries[0].PresentationStage() != "cloud_reconciling" || entries[0].Stage != activity.Pending {
			t.Fatal("cloud observation looked like an upload", entries)
		}
	}
	checkWait(s, "remote placeholder without delivery")
	if fetches.Load() != 0 {
		t.Fatal("publication check hydrated the file")
	}
	metadata := state()
	sum := sha256.Sum256(body)
	proof := AnchorIntegrityRecord{Path: rel, URL: s.RepoURL, Identity: identity, FileID: metadata.FileID,
		Revision: revision, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
	if err := BeginAnchorIntegrity(wc, &proof, true); err != nil {
		t.Fatal(err)
	}
	// An ordinary application opens, reads and closes the actual placeholder.
	file, err := os.Open(filepath.Join(wc, rel))
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(file)
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(got, body) {
		t.Fatal("read/close", readErr, closeErr)
	}
	checkWait(s, "download delivered but not verified")
	metadata = state()
	var verification struct {
		OK     bool   `json:"ok"`
		Detail string `json:"detail"`
	}
	raw := run("", "verify-download", "--root", wc, "--rel", rel, "--identity", identity, "--file-id", metadata.FileID,
		"--size", fmt.Sprint(len(body)), "--usn", metadata.USN, "--sha256", proof.SHA256)
	if json.Unmarshal(raw, &verification) != nil || !verification.OK || verification.Detail != "download_integrity_verified" {
		t.Fatalf("native verification: %s", raw)
	}
	if err := FinishAnchorIntegrity(wc, proof, true, ""); err != nil {
		t.Fatal(err)
	}
	if local, _ := cloudfiles.LocalState(filepath.Join(wc, rel)); local || cloudfiles.NotOnDisk(filepath.Join(wc, rel)) {
		t.Fatal("fixture must be fully resident, verified, but not adopted")
	}
	before := fetches.Load()
	checkWait(s, "verified download before local adoption")
	if err := s.saveCacheChecked(); err != nil {
		t.Fatal(err)
	}
	feed, err = activity.Open(feedPath, 20)
	if err != nil {
		t.Fatal(err)
	}
	s = newService()
	s.loadCache()
	checkWait(s, "resumed verified download before local adoption")
	if fetches.Load() != before {
		t.Fatal("waiting/restart forced another download")
	}
	// Real mismatch remains a blocking error even during the adoption gap.
	if err := FinishAnchorIntegrity(wc, proof, false, "checksum mismatch fixture"); err != nil {
		t.Fatal(err)
	}
	if failure := s.tryCommitMode(ctx, wc, true); errmap.Classify(failure).Key != "sync.download_integrity_held" {
		t.Fatal("real hold was hidden", failure)
	}
	if err := FinishAnchorIntegrity(wc, proof, true, ""); err != nil {
		t.Fatal(err)
	}
	metadata = state()
	write("state-set\tfixture\t" + rel + "\t" + metadata.USN + "\t1")
	select {
	case hr := <-replies:
		if hr != "0x00000000" {
			t.Fatal("adoption ACK", hr)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if local, clean := cloudfiles.LocalState(filepath.Join(wc, rel)); !local || !clean {
		t.Fatal("missing native local ACK")
	}
	cli.statuses[rel] = "normal" // The coordinator has also adopted sparse SVN metadata.
	if err := s.tryCommitMode(ctx, wc, true); err != nil {
		t.Fatal("read-only reconciliation", err)
	}
	if cli.commits != 0 || cli.adds != 0 || len(s.staging) != 0 || len(holds) != 0 || strings.Contains(journal.String(), "SYNC-2025") {
		t.Fatalf("ordinary read produced outgoing work/error: %s pending=%d", journal.String(), len(s.staging))
	}
	if entries := feed.List(); len(entries) != 1 || entries[0].PresentationStage() != "reconciled" {
		t.Fatal(entries)
	}
	if fetches.Load() != before {
		t.Fatal("reconciliation hydrated the file")
	}
	got, err = os.ReadFile(filepath.Join(wc, rel))
	if err != nil || !bytes.Equal(got, body) {
		t.Fatal("read-only content changed", err)
	}
	// The initial-delivery receipt is not a checksum leash on later edits.
	// A real modification after adoption must still enter normal publication.
	edited := append(append([]byte(nil), body...), []byte("a real local edit\n")...)
	if err := os.WriteFile(filepath.Join(wc, rel), edited, 0600); err != nil {
		t.Fatal(err)
	}
	cli.statuses[rel] = "modified"
	s.acceptEvent(watcher.Event{Path: filepath.Join(wc, rel), Rel: rel, Op: watcher.Modified, Type: watcher.EntryFile})
	if entries := feed.List(); len(entries) != 1 || entries[0].CloudReconciling || entries[0].Stage != activity.Pending {
		t.Fatal("real edit hidden as cloud reconciliation", entries)
	}
	if err := s.tryCommitMode(ctx, wc, true); err != nil {
		t.Fatal("real subsequent edit was blocked", err)
	}
	if cli.commits != 1 || cli.adds != 0 {
		t.Fatalf("real edit not published exactly once: commits=%d adds=%d", cli.commits, cli.adds)
	}
	got, err = os.ReadFile(filepath.Join(wc, rel))
	if err != nil || !bytes.Equal(got, edited) {
		t.Fatal("real local edit changed", err)
	}
}
