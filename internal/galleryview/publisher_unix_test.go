//go:build openbsd || linux

package galleryview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"filees/pkg/repoworker"
)

func labPublisher(t *testing.T) (Publisher, string) {
	t.Helper()
	s, u := nativeFixture(t)
	root := t.TempDir()
	mk := func(name string) string {
		d := filepath.Join(root, name)
		if e := os.Mkdir(d, 0700); e != nil {
			t.Fatal(e)
		}
		return d
	}
	return Publisher{s, mk("views"), mk("private"), mk("activation")}, u
}
func observed(t *testing.T, p Publisher) (view, []Change) {
	t.Helper()
	var v view
	f := realmFiles{filepath.Join(p.ViewRoot, realm), filepath.Join(p.StateRoot, realm)}
	b, e := os.ReadFile(filepath.Join(f.public, "view.json"))
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(b, &v); e != nil {
		t.Fatal(e)
	}
	cs, e := f.changes(realm)
	if e != nil {
		t.Fatal(e)
	}
	return v, cs
}
func TestGalleryCrashAfterCommit(t *testing.T) {
	ctx := context.Background()
	// Only a child of this test is given the temporary repo and root paths.
	if s := os.Getenv("FILEES_GALLERY_CRASH_FIXTURE"); s != "" {
		var f struct {
			P   Publisher
			URL string
		}
		if e := json.Unmarshal([]byte(s), &f); e != nil {
			t.Fatal(e)
		}
		e := f.P.Change(ctx, realm, func() error {
			_, cs := observed(t, f.P)
			if len(cs) != 1 || cs[0].State != "pending" {
				t.Fatal("mutation began before pending fence")
			}
			o, e := exec.Command("svn", "delete", "-q", "-m", "narrow policy", f.URL+"/admin/gallery").CombinedOutput()
			if e != nil {
				return fmt.Errorf("commit: %w %s", e, o)
			}
			os.Exit(79)
			return nil
		})
		t.Fatalf("unexpected child return: %v", e)
	}
	p, u := labPublisher(t)
	if e := p.Rebuild(ctx, realm, 1); e != nil {
		t.Fatal(e)
	}
	f, _ := json.Marshal(struct {
		P   Publisher
		URL string
	}{p, u})
	child := exec.Command(os.Args[0], "-test.run=^TestGalleryCrashAfterCommit$")
	child.Env = append(os.Environ(), "FILEES_GALLERY_CRASH_FIXTURE="+string(f))
	o, e := child.CombinedOutput()
	var x *exec.ExitError
	if !errors.As(e, &x) || x.ExitCode() != 79 {
		t.Fatalf("unexpected interruption: %v %s", e, o)
	}
	if r, e := p.head(ctx); e != nil || r != 2 {
		t.Fatal(r, e)
	}
	v, cs := observed(t, p)
	if len(v.Own) != 1 || len(cs) != 1 || cs[0].State != "pending" {
		t.Fatal("old policy is not fenced", v, cs)
	}
	if e := p.Change(ctx, realm, func() error { t.Fatal("replayed a pending change"); return nil }); e == nil {
		t.Fatal("accepted pending")
	}
	if e := p.Recover(ctx, realm, func() error { return errors.New("unknown worker") }); e == nil {
		t.Fatal("accepted uncertain recovery")
	}
	if e := p.Resume(ctx, realm, nil); !errors.Is(e, ErrUncertainMutation) {
		t.Fatal("restart without worker evidence accepted", e)
	}
	if e := p.Rebuild(ctx, realm, 1); e != nil {
		t.Fatal(e)
	}
	v, cs = observed(t, p)
	if len(cs) != 1 || cs[0].State != "pending" {
		t.Fatal("rebuild cleared pending")
	}
	// The child committed directly to the local repository, used no WC,
	// waited for svn, and our parent has reaped it with the expected exit.
	if e := p.Resume(ctx, realm, func() error { return nil }); e != nil {
		t.Fatal(e)
	}
	v, cs = observed(t, p)
	if v.Revision != 2 || v.Epoch != 3 || len(v.Own) != 0 || len(cs) != 0 {
		t.Fatal(v, cs)
	}
	if e := p.Rebuild(ctx, realm, 1); e == nil {
		t.Fatal("accepted stale rebuild")
	}
	path := filepath.Join(p.ViewRoot, realm, "view.json")
	if e := os.Remove(path); e != nil {
		t.Fatal(e)
	}
	if e := p.Rebuild(ctx, realm, 1); e == nil {
		t.Fatal("lost high water with view")
	}
	if e := p.Rebuild(ctx, realm, 2); e != nil {
		t.Fatal(e)
	}
	v, _ = observed(t, p)
	if v.Epoch != 4 || v.Revision != 2 {
		t.Fatal(v)
	}
}
func TestGalleryUncertainBeforeCommitAndReservedEpoch(t *testing.T) {
	ctx := context.Background()
	p, _ := labPublisher(t)
	if e := p.Rebuild(ctx, realm, 1); e != nil {
		t.Fatal(e)
	}
	stop := errors.New("commit never started")
	if e := p.Change(ctx, realm, func() error { return stop }); !errors.Is(e, stop) {
		t.Fatal(e)
	}
	if e := p.Recover(ctx, realm, nil); e == nil {
		t.Fatal("missing quiescence proof accepted")
	}
	if e := p.Recover(ctx, realm, func() error { return nil }); e != nil {
		t.Fatal(e)
	}
	v, cs := observed(t, p)
	if v.Epoch != 2 || v.Revision != 1 || len(v.Own) != 1 || len(cs) != 0 {
		t.Fatal(v, cs)
	}
	// Model the durable boundary after reserving epoch 3 and before the
	// rename of view.json. Restart must skip 3, not reuse it.
	err := p.locked(ctx, realm, func(f realmFiles) error {
		b, e := json.Marshal(watermark{realm, 3, 1})
		if e != nil {
			return e
		}
		return replace(filepath.Join(f.private, "watermark.json"), b, 0600)
	})
	if err != nil {
		t.Fatal(err)
	}
	if e := p.Rebuild(ctx, realm, 1); e != nil {
		t.Fatal(e)
	}
	v, _ = observed(t, p)
	if v.Epoch != 4 || len(v.Own) != 1 {
		t.Fatal(v)
	}
	// A missing counter next to a live projection is damage, not day zero.
	if e := os.Remove(filepath.Join(p.StateRoot, realm, "watermark.json")); e != nil {
		t.Fatal(e)
	}
	if e := p.Rebuild(ctx, realm, 1); e == nil {
		t.Fatal("counter reset")
	}
	if e := p.Change(ctx, realm, func() error { t.Fatal("mutation despite damaged state"); return nil }); e == nil {
		t.Fatal("counter loss accepted")
	}
}

func TestGalleryPublisherSerialization(t *testing.T) {
	ctx := context.Background()
	p, _ := labPublisher(t)
	const n = 6
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if e := p.Rebuild(ctx, realm, 1); e != nil {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	v, _ := observed(t, p)
	if v.Epoch != n {
		t.Fatal(v)
	}
	if e := p.Change(ctx, realm, func() error { return nil }); e != nil {
		t.Fatal(e)
	}
	published, cs := observed(t, p)
	if len(cs) != 0 || published.Epoch != n+1 || published.Revision != 1 {
		t.Fatal(published, cs)
	}
	if e := p.Rebuild(ctx, realm, 1); e != nil {
		t.Fatal(e)
	}
	bad := filepath.Join(p.ViewRoot, realm, "policy.fence")
	if e := os.WriteFile(bad, []byte("{"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := p.Change(ctx, realm, func() error { t.Fatal("write under damaged fence"); return nil }); e == nil {
		t.Fatal("bad fence accepted")
	}
	if e := p.Rebuild(ctx, realm, 1); e == nil {
		t.Fatal("discarded bad fence")
	}
	if !repoworker.FileLocksSupported() {
		t.Fatal("requires native flock")
	}
}
