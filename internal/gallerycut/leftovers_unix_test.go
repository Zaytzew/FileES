//go:build openbsd || linux

package gallerycut

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"filees/internal/storagewatch"
)

const testRealm = "d1ae6ff5-88e5-4849-a5fc-23185631bb9b"
const part = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff.part-3f2a9c0d1b4e7a65"

func leave(t *testing.T, b Broker, names []string) string {
	t.Helper()
	p := start(t, b)
	v := p.get(500)
	if !v.OK {
		t.Fatal(v)
	}
	for _, n := range names {
		if e := os.WriteFile(filepath.Join(b.CacheDir, n), nil, 0600); e != nil {
			t.Fatal(e)
		}
	}
	if e := json.NewEncoder(p).Encode(map[string]any{"op": "cut_release", "lease": v.Lease, "published": 0, "leftover": 0, "leftover_files": len(names), "leftover_names": names}); e != nil {
		t.Fatal(e)
	}
	var ack reply
	if err := json.NewDecoder(p).Decode(&ack); err != nil || ack != (reply{OK: true}) {
		t.Fatal(ack, err)
	}
	if _, err := os.Stat(filepath.Join(b.debtDir(), v.Lease)); err != nil {
		t.Fatal("ACK without durable result", err)
	}
	if err := b.Gate.WithExclusive(t.Context(), func() error { return nil }); err != nil {
		t.Fatal("ACK before writer completion", err)
	}
	p.Close()
	if e := <-p.result; e != nil {
		t.Fatal(e)
	}
	if e := b.Gate.WithExclusive(t.Context(), func() error { return nil }); e != nil {
		t.Fatal("finished writer blocked installer", e)
	}
	return filepath.Join(b.debtDir(), v.Lease)
}

func TestLeftoverIdentityAndPartialSweep(t *testing.T) {
	b := lab(t)
	path := leave(t, b, []string{part, part + ".mp4"})
	check := func(count int) {
		t.Helper()
		if e := b.Reconcile(t.Context()); e != nil {
			t.Fatal(e)
		}
		raw, e := os.ReadFile(path)
		if count == 0 {
			if !errors.Is(e, os.ErrNotExist) {
				t.Fatal(e)
			}
			return
		}
		var d cutDebt
		if e != nil || json.Unmarshal(raw, &d) != nil || len(d.Names) != count {
			t.Fatal(e, string(raw))
		}
	}
	check(2)
	old := b.CacheDir + "-saved"
	if e := os.Rename(b.CacheDir, old); e != nil {
		t.Fatal(e)
	}
	if e := b.Reconcile(t.Context()); e == nil {
		t.Fatal("missing directory accepted")
	}
	if e := os.Symlink(old, b.CacheDir); e != nil {
		t.Fatal(e)
	}
	if e := b.Reconcile(t.Context()); e == nil {
		t.Fatal("alias accepted")
	}
	if e := os.Remove(b.CacheDir); e != nil {
		t.Fatal(e)
	}
	if e := os.Mkdir(b.CacheDir, 0700); e != nil {
		t.Fatal(e)
	}
	check(2)
	if e := os.Remove(b.CacheDir); e != nil {
		t.Fatal(e)
	}
	if e := os.Rename(old, b.CacheDir); e != nil {
		t.Fatal(e)
	}
	n := filepath.Join(b.CacheDir, part)
	if e := os.Remove(n); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink("missing-target", n); e != nil {
		t.Fatal(e)
	}
	check(2)
	if e := os.Remove(n); e != nil {
		t.Fatal(e)
	}
	check(1)
	if e := os.Remove(n + ".mp4"); e != nil {
		t.Fatal(e)
	}
	check(0)
}

// External acceptance: explicitly supplied lab binary calling the Gallery
// writer's real playback.Cache.Sweep on this test's private directory only.
func TestIndependentGalleryWriterSweep(t *testing.T) {
	helper := os.Getenv("FILEES_LAB_GALLERY_SWEEP")
	if helper == "" {
		t.Skip("requires independent Gallery writer fixture")
	}
	b := lab(t)
	receipt := leave(t, b, []string{part})
	if out, e := exec.CommandContext(t.Context(), helper, b.CacheDir).CombinedOutput(); e != nil {
		t.Fatalf("Sweep: %v %s", e, out)
	}
	if _, e := os.Lstat(filepath.Join(b.CacheDir, part)); !errors.Is(e, os.ErrNotExist) {
		t.Fatal(e)
	}
	// A fresh reader has no previous lease or memory of the first session.
	p := start(t, b)
	p.Close()
	if e := <-p.result; e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(receipt); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("receipt not settled", e)
	}
}

func TestReleaseResultRequired(t *testing.T) {
	for _, s := range []string{`{"op":"cut_release","lease":"x"}`, `{"op":"cut_release","lease":"x","published":0,"leftover":0,"leftover_files":0,"leftover_names":null}`, `{"op":"cut_release","lease":"x","published":null,"leftover":0,"leftover_files":0,"leftover_names":[]}`, `{"op":"cut_release","lease":"x","published":0,"leftover":1,"leftover_files":0,"leftover_names":[]}`, `{"op":"cut_release","lease":"x","published":0,"leftover":0,"leftover_files":1,"leftover_names":[]}`} {
		if _, e := read(bufio.NewReader(strings.NewReader(s + "\n"))); e == nil {
			t.Fatal("accepted malformed result", s)
		}
	}
	id := strings.Repeat("f", 64)
	for _, ns := range [][]string{{part, part}, {part, strings.Replace(part, "3f2a", "4f2a", 1) + ".mp4"}, {"../" + part}, {strings.ToUpper(part)}, {part + ".mp4.mp4"}, {strings.Repeat("0", 64) + part[64:]}, {part + ".orig"}, {part[:len(part)-1]}, {id + ".mp4"}} {
		if validNames(id, ns) {
			t.Fatal(ns)
		}
	}
}

func TestReleaseCannotClearWithoutDurableResult(t *testing.T) {
	for _, mode := range []string{"legacy", "receipt-failed"} {
		t.Run(mode, func(t *testing.T) {
			b := lab(t)
			p := start(t, b)
			v := p.get(20)
			if !v.OK {
				t.Fatal(v)
			}
			m := map[string]any{"op": "cut_release", "lease": v.Lease}
			if mode == "receipt-failed" {
				if err := os.WriteFile(b.debtDir(), nil, 0600); err != nil {
					t.Fatal(err)
				}
				m["published"], m["leftover"], m["leftover_files"], m["leftover_names"] = 0, 2, 1, []string{part}
			}
			if err := json.NewEncoder(p).Encode(m); err != nil {
				t.Fatal(err)
			}
			if mode == "receipt-failed" {
				var denied reply
				if err := json.NewDecoder(p).Decode(&denied); err != nil || denied != (reply{Reason: "unavailable"}) {
					t.Fatal(denied, err)
				}
			}
			if err := <-p.result; !errors.Is(err, storagewatch.ErrUnfinishedWriter) {
				t.Fatal(err)
			}
			if err := b.Gate.WithExclusive(t.Context(), func() error { return nil }); !errors.Is(err, storagewatch.ErrUnfinishedWriter) {
				t.Fatal(err)
			}
		})
	}
}
