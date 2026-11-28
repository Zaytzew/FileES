//go:build linux || openbsd

package galleryview

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGalleryApplyAndResume(t *testing.T) {
	ctx := t.Context()
	p, u := labPublisher(t)
	if err := p.Rebuild(ctx, realm, 1); err != nil {
		t.Fatal(err)
	}
	refusal := errors.New("not the owner")
	if err := p.Apply(ctx, realm, func() error { return refusal }, func() error { t.Fatal("wrote after refusal"); return nil }); !errors.Is(err, refusal) {
		t.Fatal(err)
	}
	v, cs := observed(t, p)
	if v.Epoch != 1 || len(cs) != 0 {
		t.Fatal("refusal changed reader state", v, cs)
	}
	// Fail pinned reads only, after the real commit and successful youngest.
	shim := filepath.Join(t.TempDir(), "look")
	if p.Source.Tool != "/usr/bin/svnlook" && p.Source.Tool != "/usr/local/bin/svnlook" {
		t.Skip("requires system svnlook for the failure fixture")
	}
	if err := os.WriteFile(shim, []byte("#!/bin/sh\n[ \"$1\" = youngest ] || exit 1\nexec "+p.Source.Tool+" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	broken := p
	broken.Source.Tool = shim
	err := broken.Change(ctx, realm, func() error {
		return exec.CommandContext(ctx, "svn", "delete", "-q", "-m", "withdraw declaration", u+"/admin/gallery").Run()
	})
	if !errors.Is(err, ErrPublicationPending) {
		t.Fatal(err)
	}
	v, cs = observed(t, p)
	if len(cs) != 1 || cs[0].State != "committed" || cs[0].Revision != 2 || len(v.Own) != 1 || v.Revision != 1 {
		t.Fatal(v, cs)
	}
	if e := p.Change(ctx, realm, func() error { t.Fatal("replayed committed change"); return nil }); !errors.Is(e, ErrPublicationPending) {
		t.Fatal(e)
	}
	if err := broken.Resume(ctx, realm, nil); !errors.Is(err, ErrPublicationPending) {
		t.Fatal(err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGalleryRestartPublisherChild$")
	cmd.Env = append(os.Environ(), "FILEES_TEST_RESTART_PUBLISHER="+string(raw))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("new process: %v %s", err, b)
	}
	v, cs = observed(t, p)
	if v.Revision != 2 || v.Epoch != 2 || len(v.Own) != 0 || len(cs) != 0 {
		t.Fatal(v, cs)
	}
	if r, err := p.head(ctx); err != nil || r != 2 {
		t.Fatal("unexpected extra commit", r, err)
	}
	p.Source.Tool = "/no/such/svnlook"
	if err := p.Resume(ctx, realm, nil); err != nil {
		t.Fatal("idle resume used SVN", err)
	}
	if v, _ := observed(t, p); v.Epoch != 2 {
		t.Fatal("idle epoch changed", v)
	}
}

func TestGalleryRestartPublisherChild(t *testing.T) {
	s := os.Getenv("FILEES_TEST_RESTART_PUBLISHER")
	if s == "" {
		return
	}
	var p Publisher
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		t.Fatal(err)
	}
	if err := p.Resume(t.Context(), realm, nil); err != nil {
		t.Fatal(err)
	}
}

func TestGalleryRetryIsPublicationOnly(t *testing.T) {
	p, u := labPublisher(t)
	ctx := t.Context()
	if err := p.Rebuild(ctx, realm, 1); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "failed-once")
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	shim := filepath.Join(t.TempDir(), "look")
	script := "#!/bin/sh\nif [ \"$1\" = cat ] && [ ! -f " + quote(marker) + " ]; then touch " + quote(marker) + "; exit 1; fi\nexec " + quote(p.Source.Tool) + " \"$@\"\n"
	if err := os.WriteFile(shim, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	p.Source.Tool = shim
	n := 0
	if err := p.Change(ctx, realm, func() error {
		n++
		return exec.Command("svn", "delete", "-q", "-m", "withdraw", u+"/admin/gallery").Run()
	}); err != nil {
		t.Fatal(err)
	}
	v, cs := observed(t, p)
	if _, err := os.Stat(marker); err != nil || n != 1 || v.Revision != 2 || len(v.Own) != 0 || len(cs) != 0 {
		t.Fatal(n, v, cs, err)
	}
}

func TestGalleryInterruptedBinding(t *testing.T) {
	ctx := t.Context()
	p, url := labPublisher(t)
	if err := p.Rebuild(ctx, realm, 1); err != nil {
		t.Fatal(err)
	}
	// The child has finished the canonical commit before youngest fails.
	broken := p
	broken.Source.Tool = "/nonexistent/fixture-svnlook"
	if err := broken.Change(ctx, realm, func() error {
		return exec.Command("svn", "delete", "-q", "-m", "withdraw declaration", url+"/admin/gallery").Run()
	}); !errors.Is(err, ErrUncertainMutation) {
		t.Fatal(err)
	}
	v, cs := observed(t, p)
	if len(v.Own) != 1 || len(cs) != 1 || cs[0].State != "pending" {
		t.Fatal(v, cs)
	}
	if err := p.Resume(ctx, realm, nil); err != nil {
		t.Fatal(err)
	}
	v, cs = observed(t, p)
	if v.Revision != 2 || len(v.Own) != 0 || len(cs) != 0 {
		t.Fatal(v, cs)
	}
	// A later operation at the same HEAD cannot inherit that receipt.
	if err := p.Change(ctx, realm, func() error { return errors.New("unconfirmed") }); !errors.Is(err, ErrUncertainMutation) {
		t.Fatal(err)
	}
	if err := p.Resume(ctx, realm, nil); !errors.Is(err, ErrUncertainMutation) {
		t.Fatal("stale receipt accepted", err)
	}
	_, cs = observed(t, p)
	if len(cs) != 1 || cs[0].State != "pending" {
		t.Fatal(cs)
	}
}
