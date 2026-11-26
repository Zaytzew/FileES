package servertool

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"filees/internal/svntool"
	"filees/pkg/clientview"
	"filees/pkg/repoworker"
	v1 "filees/pkg/reservation/v1"
	"filees/pkg/serverconfig"
	"github.com/google/uuid"
)

// Opt-in timing, not a flaky speed assertion. Identical authority, real
// repositories and observation routine in both arms; no production keys.
func TestHeadBatchServerCost55(t *testing.T) {
	if os.Getenv("FILEES_BENCH_HEADS") != "1" {
		t.Skip("opt-in disposable 55-repo timing")
	}
	svn, ok := svntool.Lookup("svn")
	if !ok {
		t.Fatal("svn required")
	}
	admin, ok := svntool.Lookup("svnadmin")
	if !ok {
		t.Fatal("svnadmin required")
	}
	root := t.TempDir()
	c := serverconfig.Config{ServerID: "lab"}
	c.Activation.Root = filepath.Join(root, "activation")
	c.Activation.ServiceWorkingCopy = filepath.Join(root, "service")
	c.Activation.SVNBinary = svn
	c.Repositories.Root = filepath.Join(root, "repos")
	for _, d := range []string{c.Activation.Root, c.Repositories.Root} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	put := func(rel string, v any) {
		t.Helper()
		p := filepath.Join(c.Activation.ServiceWorkingCopy, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(p, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cid, realm := uuid.NewString(), uuid.NewString()
	v := clientview.View{Schema: clientview.Schema, ClientID: cid, RealmID: realm, ClientRole: "normal", ServerDisplayName: "Lab", Generation: 1, GeneratedAt: time.Now()}
	put("admin/clients/"+cid+".json", map[string]any{"schema": "filees.client-instance/v1", "client_id": cid, "realm_id": realm, "state": "active"})
	put("admin/realms/"+realm+".json", map[string]any{"schema": "filees.realm/v1", "realm_id": realm, "state": "active"})
	var ids []string
	for i := 0; i < 55; i++ {
		id := uuid.NewString()
		ids = append(ids, id)
		if out, err := exec.CommandContext(t.Context(), admin, "create", filepath.Join(c.Repositories.Root, id)).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
		put("admin/repositories/"+id+".json", map[string]any{"schema": repoworker.RepositorySchema, "repo_id": id, "owner_realm_id": realm, "state": "active"})
		v.Repositories = append(v.Repositories, clientview.Repository{RepoID: id, State: "active", Access: "rw", DisplayName: id, URL: "svn+ssh://_filees-data@example/" + id, OwnerRealmID: realm})
	}
	if _, err := clientview.StoreIfNewer(filepath.Join(c.Activation.ServiceWorkingCopy, "clients", cid, "view.json"), v); err != nil {
		t.Fatal(err)
	}
	sort.Strings(ids)
	q := v1.HeadRequest{Schema: v1.HeadSchema, Scope: v1.BatchScope(c.ServerID, v)}
	observe := func(ids []string) {
		t.Helper()
		q.IDs = ids
		raw, err := repositoryHeads(c, cid, q)
		if err != nil {
			t.Fatal(err)
		}
		res, err := v1.ParseHeadResponse(raw, q, c.ServerID, cid, realm)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range res.Entries {
			if e.Revision == nil || *e.Revision != 0 {
				t.Fatal("missing actual empty repo", e.ID)
			}
		}
	}
	start := time.Now()
	observe(ids)
	batch := time.Since(start)
	start = time.Now()
	for _, id := range ids {
		observe([]string{id})
	}
	t.Logf("55 real SVN roots, local server wall time: one batch %s; 55 individual requests %s", batch, time.Since(start))
}
