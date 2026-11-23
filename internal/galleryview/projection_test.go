package galleryview

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const realm = "11111111-1111-4111-8111-111111111111"
const repo = "22222222-2222-4222-8222-222222222222"
const change = "33333333-3333-4333-8333-333333333333"
const foreign = "44444444-4444-4444-8444-444444444444"

func golden(t *testing.T, file string, got []byte) {
	t.Helper()
	b, e := os.ReadFile(filepath.Join("testdata", "owner", file))
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(bytes.ReplaceAll(bytes.TrimSpace(b), []byte("\r\n"), []byte("\n")), got) {
		t.Fatalf("%s mismatch: %s", file, got)
	}
}
func nativeFixture(t *testing.T) (Source, string) {
	tool, e := exec.LookPath("svnlook")
	if e != nil {
		t.Skip("requires native SVN")
	}
	for _, name := range []string{"svn", "svnadmin"} {
		if _, e := exec.LookPath(name); e != nil {
			t.Skip("requires " + name)
		}
	}
	root := t.TempDir()
	db := filepath.Join(root, "service")
	tree := filepath.Join(root, "input")
	run := func(name string, args ...string) {
		t.Helper()
		o, e := exec.Command(name, args...).CombinedOutput()
		if e != nil {
			t.Fatalf("%s: %v: %s", name, e, o)
		}
	}
	put := func(file, data string) {
		t.Helper()
		p := filepath.Join(tree, file)
		if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(p, []byte(data), 0600); e != nil {
			t.Fatal(e)
		}
	}
	for _, owner := range []string{realm, foreign} {
		put("admin/realms/"+owner+".json", fmt.Sprintf(`{"schema":"filees.realm/v1","realm_id":%q,"state":"active"}`, owner))
	}
	for _, r := range []struct{ id, owner string }{{repo, realm}, {foreign, foreign}} {
		put("admin/repositories/"+r.id+".json", fmt.Sprintf(`{"schema":"filees.repository/v1","repo_id":%q,"owner_realm_id":%q,"state":"active"}`, r.id, r.owner))
		put("admin/gallery/declarations/"+r.id+".json", `[{"prefix":"","galerize":true,"shared":false},{"prefix":"Zdjęcia/Ślub","galerize":false,"shared":true}]`)
	}
	run("svnadmin", "create", db)
	u := url.URL{Scheme: "file", Path: "/" + strings.TrimLeft(filepath.ToSlash(db), "/")}
	run("svn", "import", "-q", "-m", "fixture", tree, u.String())
	return Source{tool, db, "/var/filees/repos"}, u.String()
}
func TestPinnedOwnerProjection(t *testing.T) {
	s, u := nativeFixture(t)
	if b, err := exec.Command("svn", "delete", "-q", "-m", "remove declarations", u+"/admin/gallery").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	build := func(owner string, rev int64) ([]byte, error) {
		return s.Build(context.Background(), owner, rev, 42, now)
	}
	old, e := build(realm, 1)
	if e != nil {
		t.Fatal(e)
	}
	golden(t, "view.json", old)
	empty, e := build(realm, 2)
	if e != nil {
		t.Fatal(e)
	}
	var v view
	if json.Unmarshal(empty, &v) != nil || v.Own == nil || len(v.Own) != 0 || v.Incoming == nil || v.Revision != 2 {
		t.Fatalf("not an empty view: %s", empty)
	}
	for _, tc := range []struct {
		realm string
		rev   int64
	}{{change, 2}, {realm, 3}, {realm, 0}} {
		if b, e := build(tc.realm, tc.rev); e == nil || b != nil {
			t.Fatal("unconfirmed state produced a document")
		}
	}
}
func TestFenceWire(t *testing.T) {
	for _, r := range []int64{1, 2, 3} {
		b, blocked, e := Fence(realm, r, []Change{{change, "committed", 2}})
		if e != nil || blocked != (r < 2) {
			t.Fatal(r, blocked, e)
		}
		golden(t, "policy.fence", b)
	}
	if b, blocked, e := Fence(realm, 1, nil); e != nil || b != nil || blocked {
		t.Fatal("absent fence")
	}
	if _, blocked, e := Fence(realm, 99, []Change{{change, "pending", 0}, {foreign, "committed", 1}}); e != nil || !blocked {
		t.Fatal("pending fence")
	}
	for _, cs := range [][]Change{{{change, "pending", 2}}, {{change, "committed", 0}}, {{change, "other", 1}}, {{change, "pending", 0}, {change, "committed", 2}}} {
		if _, b, e := Fence(realm, 99, cs); !b || e == nil {
			t.Fatal(cs)
		}
	}
}
func TestInvalidDeclarations(t *testing.T) {
	if _, err := declared(repo, "/srv/repos", []byte(`[{"prefix":"Zdjęcia","prefix":"","galerize":true,"shared":true}]`)); err == nil {
		t.Fatal("ambiguous prefix accepted")
	}
	for _, raw := range []string{`null`, `{}`, `[{"galerize":true,"shared":true}]`, `[{"prefix":"../bad","galerize":true,"shared":true}]`, `[{"prefix":"","galerize":true,"shared":false},{"prefix":"","galerize":false,"shared":true}]`} {
		if _, e := declared(repo, "/srv/repos", []byte(raw)); e == nil {
			t.Fatal(raw)
		}
	}
}
