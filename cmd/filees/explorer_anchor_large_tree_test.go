//go:build !nocfapi

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"filees/pkg/client"
	"filees/pkg/localrepo"
)

// The child models only placeholder acknowledgements, never document reads.
func init() {
	if trace := os.Getenv("FILEES_TEST_LARGE_SEED_TRACE"); trace != "" && len(os.Args) > 1 && os.Args[1] == "placeholders" {
		input, _ := io.ReadAll(os.Stdin)
		previous, _ := os.ReadFile(trace)
		f, err := os.OpenFile(trace, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			os.Exit(2)
		}
		fmt.Fprintln(f, strings.Count(string(input), "\n"))
		f.Close()
		if os.Getenv("FILEES_TEST_LARGE_SEED_FAIL_SECOND") == "1" && len(previous) > 0 {
			fmt.Println(`{"ok":false,"error":"fixture interrupted"}`)
		} else {
			fmt.Println(`{"ok":true}`)
		}
		os.Exit(0)
	}
}

func largeSeedListing(n int) string {
	var listing strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&listing, "{\"path\":\"img%06d.jpg\",\"kind\":\"file\",\"size\":1048576}\n", i)
	}
	return listing.String()
}

func TestLargeAnchorSeedBatchesAndResumesWithoutGlobalIntent(t *testing.T) {
	const files = 20005
	point := t.TempDir()
	if err := os.Mkdir(filepath.Join(point, ".filees"), 0700); err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(t.TempDir(), "calls")
	t.Setenv("FILEES_TEST_LARGE_SEED_TRACE", trace)
	t.Setenv("FILEES_TEST_LARGE_SEED_FAIL_SECOND", "1")
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reader := &conversionSeedReader{body: largeSeedListing(files), summary: client.HistoryTreeSummary{Revision: 521, Files: files}}
	intent := &sync.Mutex{}
	intent.Lock() // unrelated lifecycle work must not serialize network/seed
	defer intent.Unlock()
	m := &anchorManager{helper: helper, localIntentMu: intent, newSVN: func(string) (client.Client, error) { return reader, nil }}
	r := localrepo.Record{ServerID: "fixture", RepoURL: "svn+ssh://fixture/repo", LocalPath: point}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.seedAt(ctx, r, 521); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if _, err := os.Stat(trace); !os.IsNotExist(err) {
		t.Fatal("canceled seed reached helper")
	}
	if err := m.seedAt(t.Context(), r, 521); err == nil || !strings.Contains(err.Error(), "fixture interrupted") {
		t.Fatalf("partial failure: %v", err)
	}
	if _, err := os.Stat(anchorSeedPath(point)); !os.IsNotExist(err) {
		t.Fatal("partial seed acknowledged")
	}
	t.Setenv("FILEES_TEST_LARGE_SEED_FAIL_SECOND", "0")
	if err := m.seedAt(t.Context(), r, 521); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(anchorSeedPath(point))
	var seed anchorSeed
	if err != nil || json.Unmarshal(raw, &seed) != nil || seed.Files != files || seed.Revision != 521 {
		t.Fatalf("receipt: %s %v", raw, err)
	}
	calls, err := os.ReadFile(trace)
	if err != nil || string(calls) != "4000\n4000\n4000\n4000\n4000\n4000\n4000\n5\n" {
		t.Fatalf("unbounded/missing batches: %s %v", calls, err)
	}
	if reader.headReads != 0 {
		t.Fatal("seed changed bound revision")
	}
}

func TestAnchorTreeBudgetIsSeparateFromUserBatch(t *testing.T) {
	if anchorBatchFileLimit != 20000 || anchorBatchPathBytes != 8<<20 {
		t.Fatal("user action limits relaxed")
	}
	for _, sample := range [][2]int{{20001, 8<<20 + 1}, {anchorTreeNodeLimit, anchorTreePathBytes}} {
		if err := checkAnchorTreeBudget(sample[0], sample[1]); err != nil {
			t.Fatal(err)
		}
	}
	for _, sample := range [][2]int{{anchorTreeNodeLimit + 1, 0}, {1, anchorTreePathBytes + 1}} {
		if err := checkAnchorTreeBudget(sample[0], sample[1]); err == nil || !strings.Contains(err.Error(), "entries") {
			t.Fatal("budget not enforced", err)
		}
	}
	nodes := make([]anchorRemoteNode, 20001)
	for i := range nodes {
		path := fmt.Sprintf("img%06d.jpg", i)
		id, err := anchorRemoteIdentity(path, 521, 1)
		if err != nil {
			t.Fatal(err)
		}
		nodes[i] = anchorRemoteNode{client.HistoryTreeNode{Path: path, Kind: "file", Size: 1}, id}
	}
	if err := validateAnchorRemoteNodes(nodes); err != nil {
		t.Fatal(err)
	}
	nodes[len(nodes)-1] = nodes[0]
	if err := validateAnchorRemoteNodes(nodes); err == nil {
		t.Fatal("large tree bypassed duplicate check")
	}
}

func TestLargeAnchorSeedRejectsOverBudgetBeforePlaceholders(t *testing.T) {
	point := t.TempDir()
	trace := filepath.Join(t.TempDir(), "calls")
	t.Setenv("FILEES_TEST_LARGE_SEED_TRACE", trace)
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reader := &conversionSeedReader{body: largeSeedListing(anchorTreeNodeLimit + 1), summary: client.HistoryTreeSummary{Revision: 521, Files: anchorTreeNodeLimit + 1}}
	m := &anchorManager{helper: helper, newSVN: func(string) (client.Client, error) { return reader, nil }}
	err = m.seedAt(t.Context(), localrepo.Record{LocalPath: point}, 521)
	if err == nil || !strings.Contains(err.Error(), "250001/250000") {
		t.Fatal("missing precise budget refusal", err)
	}
	if _, err := os.Stat(trace); !os.IsNotExist(err) {
		t.Fatal("over-budget tree reached helper", err)
	}
	if _, err := os.Stat(anchorSeedPath(point)); !os.IsNotExist(err) {
		t.Fatal("over-budget seed acknowledged", err)
	}
}
