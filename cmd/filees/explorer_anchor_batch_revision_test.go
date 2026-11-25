//go:build !nocfapi

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"filees/pkg/client"
	"filees/pkg/localrepo"
)

func TestBatchConfirmsAllPinnedRevisionsBeforeHydration(t *testing.T) {
	size := int64(len("fixture"))
	var files []anchorBatchFile
	for i := 0; i < 23; i++ {
		rel := fmt.Sprintf("docs/plan-%d.pdf", i)
		pin := int64(264)
		if i == 5 {
			pin = 206
		}
		id, err := anchorRemoteIdentity(rel, pin, size)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, anchorBatchFile{rel: rel, state: cfapiAnswer{Identity: id, Size: &size}})
	}
	for _, test := range []struct {
		path   string
		refuse bool
	}{{"other", false}, {"docs/plan-5.pdf", true}, {"Docs", true}, {"", true}, {"docs/plan-4.pdf", false}} {
		reads := 0
		err := confirmBatchRevisions(t.Context(), files, 264, func(ctx context.Context, base, head int64) ([]client.HistoryCommit, error) {
			reads++
			if base != 206 || head != 264 {
				t.Fatalf("wrong proof interval %d..%d", base, head)
			}
			return []client.HistoryCommit{{Revision: 250, Changes: []client.HistoryChange{{Path: test.path, Action: "R"}}}}, nil
		})
		if (err != nil) != test.refuse || reads != 1 {
			t.Fatalf("%q: reads=%d err=%v", test.path, reads, err)
		}
		if err == nil && (files[5].fetchRevision != 206 || files[4].fetchRevision != 264) {
			t.Fatal("wrong revision for confirmed download")
		}
		if test.path == "other" {
			reader := &anchorPinnedFileProbe{size: size}
			m := &anchorManager{newSVN: func(string) (client.Client, error) { return reader, nil }}
			record := localrepo.Record{ServerID: "test", RepoURL: "svn://example.test/project", LocalPath: t.TempDir()}
			count, err := runAnchorBatch(t.Context(), anchorBatchSelection{files: files}, func(ctx context.Context, f anchorBatchFile) error {
				dest, _, err := m.materializeAt(ctx, record, f.state.Identity, f.fetchRevision, *f.state.Size)
				if err != nil {
					return err
				}
				return os.RemoveAll(filepath.Dir(dest))
			})
			if err != nil || count != 23 || reader.headReads != 0 {
				t.Fatalf("downloaded %d/23, HEAD reads %d: %v", count, reader.headReads, err)
			}
		}
	}
}
