//go:build windows && native_cfapi_probe && !nocfapi

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filees/pkg/client"
	"filees/pkg/commit"
	"filees/pkg/localrepo"
)

type anchorStartupFetchReader struct {
	client.Client
	data             []byte
	started, proceed chan struct{}
	once             sync.Once
	fail             bool
}

func (r *anchorStartupFetchReader) Revision(context.Context, string) (int64, error) { return 7, nil }
func (r *anchorStartupFetchReader) HistoryFetchFile(ctx context.Context, _ string, revision int64, dest string) (int64, error) {
	if revision != 7 {
		return 0, fmt.Errorf("unpinned revision %d", revision)
	}
	r.once.Do(func() { close(r.started) })
	select {
	case <-r.proceed:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	if r.fail {
		return 0, errors.New("isolated server read failure")
	}
	return int64(len(r.data)), os.WriteFile(dest, r.data, 0600)
}

// No sleeps or automatic retries: hold the first pinned server read while
// the same connected provider receives the seed->HEAD metadata mutation.
func TestAnchorStartupFetchKeepsIdentityUntilTransferCompletes(t *testing.T) {
	for _, tc := range []struct{ legacy, fail, restart bool }{{legacy: true}, {}, {fail: true}, {legacy: true, restart: true}} {
		t.Run(fmt.Sprintf("legacy=%t/fail=%t/restart=%t", tc.legacy, tc.fail, tc.restart), func(t *testing.T) {
			legacy := tc.legacy
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, ".filees"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(anchorSeedPath(root), []byte(`{"schema":"filees.anchor-seed/v1","revision":7,"files":2}`), 0600); err != nil {
				t.Fatal(err)
			}
			data := bytes.Repeat([]byte("pinned first download\n"), 4096)
			id, _ := anchorRemoteIdentity("first.bin", 7, int64(len(data)))
			identity := id
			if legacy {
				identity = "first.bin"
			}
			p := newLocalStateProbe(t, root, "", fmt.Sprintf("f\t%d\t%s\tfirst.bin\nf\t1\tother.bin\tother.bin\n", len(data), identity))
			p.stop()
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			reader := &anchorStartupFetchReader{data: data, started: make(chan struct{}), proceed: make(chan struct{}), fail: tc.fail}
			var release sync.Once
			unblock := func() { release.Do(func() { close(reader.proceed) }) }
			defer unblock()
			m := &anchorManager{helper: p.helper, newSVN: func(string) (client.Client, error) { return reader, nil }}
			record := localrepo.Record{RepoURL: "svn://fixture/repo", LocalPath: root}
			cache := &anchorFetchCache{}
			defer cache.close()
			streams, err := startAnchorHelper(ctx, p.helper, root)
			if err != nil {
				t.Fatal(err)
			}
			connected := make(chan struct{})
			bridge := &anchorBridge{root: root, onConnected: func(context.Context) { close(connected) },
				materialize: func(c context.Context, identity string) (string, int64, error) {
					return m.materializeTransfer(c, record, identity, 0, -1, cache)
				},
				materializePinned: func(c context.Context, identity string, revision, size int64) (string, int64, error) {
					return m.materializeTransfer(c, record, identity, revision, size, cache)
				}}
			done := make(chan error, 1)
			go func() { done <- bridge.serve(ctx, streams) }()
			var stopOnce sync.Once
			stopProvider := func() {
				stopOnce.Do(func() {
					cancel()
					streams.abort()
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("provider not reaped")
					}
				})
			}
			defer stopProvider()
			select {
			case <-connected:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			before, err := inspectAnchorDeleteFileState(ctx, p.helper, root, "first.bin")
			if err != nil {
				t.Fatal(err)
			}
			hydrated := make(chan error, 1)
			go func() {
				answer, err := m.call(ctx, "", "hydrate", "--root", root, "--rel", "first.bin")
				if err == nil && !answer.OK {
					err = fmt.Errorf("%s (%s)", answer.Error, answer.HResult)
				}
				hydrated <- err
			}()
			select {
			case <-reader.started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			next := id
			if !legacy {
				next, _ = anchorRemoteIdentity("first.bin", 8, int64(len(data)))
			}
			mutErr := bridge.connectedCommand(ctx, "tree-set", "tree-set", "first.bin", "f", fmt.Sprint(len(data)), identity, next, "0")
			after, inspectErr := inspectAnchorDeleteFileState(ctx, p.helper, root, "first.bin")
			t.Logf("paused pinned fetch: before identity=%q FileID=%s USN=%s; after identity=%q FileID=%s USN=%s; mutation=%v", before.Identity, before.FileID, before.USN, after.Identity, after.FileID, after.USN, mutErr)
			if mutErr == nil || !strings.HasSuffix(mutErr.Error(), "0x800700aa") {
				t.Errorf("active fetch did not defer metadata mutation: %v", mutErr)
			}
			if inspectErr != nil || after.FileID != before.FileID || after.Identity != before.Identity || after.USN != before.USN {
				t.Errorf("pending fetch object changed: %+v %v", after, inspectErr)
			}
			// A different object is not serialized behind this network read.
			other, _ := anchorRemoteIdentity("other.bin", 7, 1)
			if err := bridge.connectedCommand(ctx, "tree-set", "tree-set", "other.bin", "f", "1", "other.bin", other, "0"); err != nil {
				t.Error("unrelated file blocked", err)
			}
			if tc.restart {
				stopProvider()
			}
			unblock()
			select {
			case err := <-hydrated:
				if err != nil && !tc.fail && !tc.restart {
					t.Fatal("first hydration refused", err)
				}
				if err == nil && (tc.fail || tc.restart) {
					t.Fatal("interrupted transfer declared complete")
				}
			case <-ctx.Done():
				if !tc.restart {
					t.Fatal(ctx.Err())
				}
				<-hydrated
			}
			if tc.fail || tc.restart {
				if _, err := commit.ReadAnchorIntegrity(root, "first.bin"); !os.IsNotExist(err) {
					t.Fatal("failed transfer created delivery proof", err)
				}
				if tc.restart {
					// A new provider process must not inherit an abandoned guard.
					resumed := newLocalStateProbe(t, root, "", "")
					resumed.write(strings.Join([]string{"tree-set", "restart", "first.bin", "f", fmt.Sprint(len(data)), identity, next, "0"}, "\t"))
					select {
					case reply := <-resumed.reply:
						if reply[2] != hresultOK {
							t.Fatal("restart retained fetch guard", reply)
						}
					case <-t.Context().Done():
						t.Fatal(t.Context().Err())
					}
				} else if err := bridge.connectedCommand(ctx, "tree-set", "tree-set", "first.bin", "f", fmt.Sprint(len(data)), identity, next, "0"); err != nil {
					t.Fatal("failed fetch leaked exclusion", err)
				}
				return
			}
			if err := m.verifyAnchorIntegrity(ctx, record, identity, 7); err != nil {
				t.Fatal("read-back proof", err)
			}
			proof, err := commit.ReadAnchorIntegrity(root, "first.bin")
			if err != nil || proof.Phase != "verified" || proof.FileID != before.FileID || proof.Revision != 7 {
				t.Fatal("missing verified delivery", proof, err)
			}
			got, err := os.ReadFile(filepath.Join(root, "first.bin"))
			if err != nil || !bytes.Equal(got, data) {
				t.Fatal("wrong delivered bytes", err)
			}
		})
	}
}
