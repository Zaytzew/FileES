//go:build openbsd || linux

package galleryview

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	control "filees/pkg/control/v1"
	"github.com/google/uuid"
)

func TestGalleryTicketDecision(t *testing.T) {
	ctx := t.Context()
	const child = "FILEES_GALLERY_TICKET_CRASH_FIXTURE"
	type crashFixture struct {
		P                         Publisher
		Client, Op, Tool, Wrapper string
		Commit                    bool
		Payload                   control.GalleryDeclaration
	}
	if raw := os.Getenv(child); raw != "" {
		var f crashFixture
		if e := json.Unmarshal([]byte(raw), &f); e != nil {
			t.Fatal(e)
		}
		// The wrapper can kill only this fixture process, never the test runner.
		script := "#!/bin/sh\n"
		if f.Commit {
			script += fmt.Sprintf("%q \"$@\" || exit 41\n", f.Tool)
		}
		script += fmt.Sprintf("test \"$PPID\" = %d || exit 42\nkill -KILL \"$PPID\"\n", os.Getpid())
		if e := os.WriteFile(f.Wrapper, []byte(script), 0700); e != nil {
			t.Fatal(e)
		}
		t.Fatal("worker survived fault", f.P.SetDeclaration(ctx, f.Wrapper, realm, f.Client, f.Op, f.Payload, func() error { return nil }))
	}
	p, url := labPublisher(t)
	tool, e := exec.LookPath("svnmucc")
	if e != nil {
		t.Skip("requires svnmucc")
	}
	client := uuid.NewString()
	cmd := exec.Command(tool, "-m", "fixture", "--", "mkdir", url+"/admin/clients", "put", "-", url+"/admin/clients/"+client+".json")
	cmd.Stdin = bytes.NewBufferString(fmt.Sprintf(`{"schema":"filees.client-instance/v1","state":"active","realm_id":%q,"client_id":%q}`, realm, client))
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatal(e, string(b))
	}
	head := func() int64 {
		t.Helper()
		r, e := p.head(ctx)
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	readRows := func() []policyRow {
		t.Helper()
		var x []policyRow
		if e := p.Source.cat(ctx, head(), "admin/gallery/declarations/"+repo+".json", &x); e != nil {
			t.Fatal(e)
		}
		return x
	}
	admit := func() error { return nil }
	d := control.GalleryDeclaration{RepoID: repo, Prefix: "nowe zdjęcia", Galerize: true}
	start := head()
	denied := d
	denied.RepoID = foreign
	if e = p.SetDeclaration(ctx, tool, realm, client, uuid.NewString(), denied, admit); !errors.Is(e, ErrDeclarationDenied) || head() != start {
		t.Fatal("foreign", e)
	}
	if e = p.SetDeclaration(ctx, tool, realm, client, uuid.NewString(), d, func() error { return ErrDeclarationDenied }); !errors.Is(e, ErrDeclarationDenied) || head() != start {
		t.Fatal("session", e)
	}
	for _, committed := range []bool{true, false} {
		op := uuid.NewString()
		wrap := filepath.Join(t.TempDir(), "lost-worker-ack")
		before := head()
		d.Shared = !d.Shared
		fixture, e := json.Marshal(crashFixture{p, client, op, tool, wrap, committed, d})
		if e != nil {
			t.Fatal(e)
		}
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGalleryTicketDecision$")
		cmd.Env = append(os.Environ(), child+"="+string(fixture))
		out, e := cmd.CombinedOutput()
		if e == nil || cmd.ProcessState == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("not the intended worker crash: %v %s", e, out)
		}
		if _, e = os.Stat(filepath.Join(p.ViewRoot, realm, "policy.fence")); e != nil {
			t.Fatal("no fence", e)
		}
		var intent declarationIntent
		raw, e := os.ReadFile(filepath.Join(p.StateRoot, realm, intentFile))
		if e != nil || json.Unmarshal(raw, &intent) != nil {
			t.Fatal(e)
		}
		missing, e := p.Source.dirs(ctx, before, intent.slot())
		if e != nil {
			t.Fatal(e)
		}
		if e = p.ResumeDeclarations(ctx, realm, tool); e != nil {
			t.Fatal("recover", e)
		}
		if r := head(); r != before+1 {
			t.Fatalf("expected exactly one decision revision, got r%d after r%d", r, before)
		}
		v, cs := observed(t, p)
		if len(cs) != 0 || v.Revision != head() {
			t.Fatalf("not published: %+v %+v", v, cs)
		}
		rows := readRows()
		if len(rows) != 3 || rows[0].Prefix != "" || rows[1].Prefix != "Zdjęcia/Ślub" || rows[2] != (policyRow{d.Prefix, true, true}) {
			t.Fatal("lost or overwritten policy", rows)
		}
		e = p.SetDeclaration(ctx, tool, realm, client, op, d, admit)
		if committed && e != nil || !committed && !errors.Is(e, ErrDeclarationAborted) {
			t.Fatal("replay", e)
		}
		other := d
		other.Galerize = false
		if e = p.SetDeclaration(ctx, tool, realm, client, op, other, admit); !errors.Is(e, ErrDeclarationDenied) {
			t.Fatal("changed replay", e)
		}
		if e = p.writeDecision(ctx, tool, before, intent, missing, nil, []byte("[]")); e == nil || head() != before+1 {
			t.Fatal("late writer escaped decision", e)
		}
	}
	checkDenied := func(who string) {
		t.Helper()
		rev := head()
		if e := p.SetDeclaration(ctx, tool, realm, who, uuid.NewString(), d, admit); !errors.Is(e, ErrDeclarationDenied) || head() != rev {
			t.Fatalf("authority check: %v", e)
		}
		if _, e := os.Stat(filepath.Join(p.ViewRoot, realm, "policy.fence")); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("refusal left a fence", e)
		}
	}
	mobile := uuid.NewString()
	cmd = exec.Command(tool, "-m", "fixture mobile", "--", "put", "-", url+"/admin/clients/"+mobile+".json")
	cmd.Stdin = bytes.NewBufferString(fmt.Sprintf(`{"schema":"filees.client-instance/v1","state":"active","realm_id":%q,"client_id":%q,"kind":"mobile"}`, realm, mobile))
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatal(e, string(b))
	}
	checkDenied(mobile)
	cmd = exec.Command(tool, "-m", "fixture future recipient", "--", "mkdir", url+"/admin/grants", "mkdir", url+"/admin/grants/"+repo, "put", "-", url+"/admin/grants/"+repo+"/"+foreign+".json")
	cmd.Stdin = bytes.NewBufferString("{}")
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatal(e, string(b))
	}
	checkDenied(client)
}
