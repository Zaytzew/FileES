//go:build filees_gallery_preview && (linux || openbsd)

package servertool

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"bytes"
	"filees/internal/galleryview"
	"filees/internal/svnurl"
	"filees/pkg/activation"
	control "filees/pkg/control/v1"
	"filees/pkg/serverconfig"
	"fmt"
	"github.com/google/uuid"
)

func TestGalleryRecoveryInServer(t *testing.T) {
	const child = "FILEES_TEST_GALLERY_POLICY_RECOVER"
	if path := os.Getenv(child); path != "" {
		os.Exit(RunOperation([]string{"-config", path, "recover"}, os.Stdout, os.Stderr))
	}
	for _, external := range []bool{false, true} {
		t.Run(fmt.Sprintf("external=%t", external), func(t *testing.T) { testGalleryRecoveryLayout(t, child, external) })
	}
}

func TestGalleryWorkerRequiresSinglePreparedRealm(t *testing.T) {
	parent := t.TempDir()
	c := serverconfig.Config{Gallery: &serverconfig.GalleryFile{ViewRoot: filepath.Join(parent, "gallery-view")}}
	c.Repositories.ResultsRoot = filepath.Join(parent, "private")
	if externalGalleryDirectory(c) != "" {
		t.Fatal("granted a missing external directory")
	}
	if err := os.Symlink(parent, c.Gallery.ViewRoot); err != nil {
		t.Fatal(err)
	}
	if externalGalleryDirectory(c) != "" {
		t.Fatal("granted an alias")
	}
	root := t.TempDir()
	a, b := uuid.NewString(), uuid.NewString()
	if err := checkPreparedGalleryRealm(root, a); err == nil {
		t.Fatal("adopted empty root")
	}
	if err := os.Mkdir(filepath.Join(root, a), 0750); err != nil {
		t.Fatal(err)
	}
	if err := checkPreparedGalleryRealm(root, a); err != nil {
		t.Fatal(err)
	}
	if err := checkPreparedGalleryRealm(root, b); err == nil {
		t.Fatal("adopted different realm")
	}
	if err := os.Mkdir(filepath.Join(root, b), 0750); err != nil {
		t.Fatal(err)
	}
	if err := checkPreparedGalleryRealm(root, a); err == nil {
		t.Fatal("shared group spans realms")
	}
}

func testGalleryRecoveryLayout(t *testing.T, child string, external bool) {
	f := newS3WorkerFixture(t, "gallery-restart@example.test")
	c, e := serverconfig.LoadFor(f.configPath, serverconfig.SecretActivation)
	if e != nil {
		t.Fatal(e)
	}
	m, e := activation.New(c.Activation, nil)
	if e != nil {
		t.Fatal(e)
	}
	owner := (&realmRemovalE2EFixture{now: time.Now().UTC(), manager: m}).activate(t, uuid.NewString())
	base := filepath.Dir(f.configPath)
	results := filepath.Join(base, "repo-results")
	pub := filepath.Join(results, "gallery-view", owner.RealmID)
	if external {
		pub = filepath.Join(base, "published", "gallery-view", owner.RealmID)
	}
	for _, dir := range []string{results, pub, filepath.Join(base, "repos"), filepath.Join(c.Activation.Root, "gallery-publication")} {
		if e = os.MkdirAll(dir, 0700); e != nil {
			t.Fatal(e)
		}
	}
	raw, e := os.ReadFile(f.configPath)
	if e != nil {
		t.Fatal(e)
	}
	var cfg map[string]any
	if e = json.Unmarshal(raw, &cfg); e != nil {
		t.Fatal(e)
	}
	cfg["gallery"] = map[string]any{"enabled": true, "realm_id": owner.RealmID, "max_cut": "1m"}
	if external {
		cfg["gallery"].(map[string]any)["view_root"] = filepath.Dir(pub)
	}
	r := cfg["repositories"].(map[string]any)
	r["root"] = filepath.Join(base, "repos")
	r["results_root"] = results
	for key, name := range map[string]string{"svnadmin_binary": "svnadmin", "svnlook_binary": "svnlook"} {
		path, e := exec.LookPath(name)
		if e != nil {
			t.Fatal(e)
		}
		r[key] = path
	}
	r["data_authz_file"] = filepath.Join(c.Activation.Root, "data.authz")
	raw, e = json.Marshal(cfg)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(f.configPath, raw, 0600); e != nil {
		t.Fatal(e)
	}
	head := func() int64 {
		b, e := exec.Command("svnlook", "youngest", c.Activation.ServiceRepository).Output()
		if e != nil {
			t.Fatal(e)
		}
		n, e := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if e != nil {
			t.Fatal(e)
		}
		return n
	}
	rev := head()
	set := func(ch galleryview.Change) {
		b, _, e := galleryview.Fence(owner.RealmID, rev, []galleryview.Change{ch})
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(pub, "policy.fence"), b, 0640); e != nil {
			t.Fatal(e)
		}
	}
	run := func(want int) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestGalleryRecoveryInServer$")
		cmd.Env = append(os.Environ(), child+"="+f.configPath)
		b, e := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("recover: %v %s; want %d", e, b, want)
		}
	}
	run(ExitOK) // first start must publish a real empty gallery
	initial, e := os.ReadFile(filepath.Join(pub, "view.json"))
	if e != nil {
		t.Fatal(e)
	}
	run(ExitOK)
	idle, e := os.ReadFile(filepath.Join(pub, "view.json"))
	if e != nil || string(initial) != string(idle) {
		t.Fatal("idle recovery changed view", e)
	}
	set(galleryview.Change{ID: uuid.NewString(), State: "committed", Revision: rev})
	normalRequest := func() {
		t.Helper()
		if _, err := (guiBlobProcessTransport{config: f.configPath, client: owner.ClientID}).GUIBlob(t.Context(), "lab", nil); err != nil {
			t.Fatal(err)
		}
	}
	normalRequest() // ordinary IPC ticket starts a worker, no recovery command
	if _, e = os.Stat(filepath.Join(pub, "policy.fence")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("not reconciled", e)
	}
	var v struct {
		Realm    string `json:"realm_id"`
		Revision int64  `json:"source_rev"`
		Own      []json.RawMessage
	}
	raw, e = os.ReadFile(filepath.Join(pub, "view.json"))
	if e != nil || json.Unmarshal(raw, &v) != nil || v.Realm != owner.RealmID || v.Revision < rev || v.Own == nil || len(v.Own) != 0 {
		t.Fatal("not a current empty gallery", string(raw), e)
	}
	checkGalleryWorkerTicket(t, f.configPath, owner.ClientID, owner.RealmID, c.Activation.ServiceRepository, pub)
	set(galleryview.Change{ID: uuid.NewString(), State: "pending"})
	normalRequest() // uncertainty in Gallery must not stop unrelated tickets
	run(ExitTempFail)
	if _, e = os.Stat(filepath.Join(pub, "policy.fence")); e != nil {
		t.Fatal("lost pending", e)
	}
}

// Use the server-selected identity and a fresh real worker for every frame.
func checkGalleryWorkerTicket(t *testing.T, config, client, realm, db, viewDir string) {
	t.Helper()
	repo := uuid.NewString()
	tool, e := exec.LookPath("svnmucc")
	if e != nil {
		t.Fatal(e)
	}
	u := svnurl.File(db) + "/admin/repositories"
	args := []string{"-m", "test repository", "--"}
	if e := exec.Command("svnlook", "tree", "-N", db, "admin/repositories").Run(); e != nil {
		args = append(args, "mkdir", u)
	}
	cmd := exec.Command(tool, append(args, "put", "-", u+"/"+repo+".json")...)
	cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"schema":"filees.repository/v1","state":"active","repo_id":%q,"owner_realm_id":%q}`, repo, realm))
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatal(e, string(b))
	}
	head := func() string {
		b, e := exec.Command("svnlook", "youngest", db).Output()
		if e != nil {
			t.Fatal(e)
		}
		return string(b)
	}
	op := uuid.NewString()
	d := control.GalleryDeclaration{RepoID: repo, Prefix: "Ślub", Galerize: true}
	call := func(as string, d control.GalleryDeclaration, want control.ResultStatus) {
		t.Helper()
		ticket, e := control.NewTicket(op, uuid.NewString(), control.TicketSetGalleryDeclaration, client, d, time.Now())
		if e != nil {
			t.Fatal(e)
		}
		raw, e := json.Marshal(ticket)
		if e != nil {
			t.Fatal(e)
		}
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestGUIBlobWorkerProcess$")
		cmd.Env = append(os.Environ(), "FILEES_GUI_BLOB_WORKER=1", "FILEES_GUI_BLOB_CONFIG="+config, "FILEES_GUI_BLOB_CLIENT="+as)
		cmd.Stdin = bytes.NewReader(raw)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		b, e := cmd.Output()
		if as != client {
			if e == nil {
				t.Fatalf("identity mismatch accepted: %s", b)
			}
			return
		}
		if e != nil {
			t.Fatal(e, stderr.String())
		}
		result, e := control.ParseResult(b)
		if e != nil || result.Status != want || result.OperationID != op || result.RequestID != ticket.RequestID {
			t.Fatalf("ticket: %v %s %s", e, b, stderr.String())
		}
	}
	call(client, d, control.ResultOK)
	rev := head()
	b, e := os.ReadFile(filepath.Join(viewDir, "view.json"))
	if e != nil || !bytes.Contains(b, []byte(repo)) || !bytes.Contains(b, []byte(d.Prefix)) {
		t.Fatal("worker did not publish", e, string(b))
	}
	call(client, d, control.ResultOK)
	call(uuid.NewString(), d, control.ResultError)
	d.Shared = true
	call(client, d, control.ResultError)
	if head() != rev {
		t.Fatal("duplicate, substituted identity or changed replay advanced HEAD")
	}
}
