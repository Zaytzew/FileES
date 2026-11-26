//go:build openbsd

package servertool

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"filees/internal/obsandbox"
	"filees/internal/svnurl"
	"filees/pkg/activation"
	"filees/pkg/clientview"
	"filees/pkg/onboarding"
	"filees/pkg/repoworker"
	v1 "filees/pkg/reservation/v1"
	"filees/pkg/reservationclient"
	"filees/pkg/serverconfig"
	"fmt"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNativeLabHead2469(t *testing.T) {
	worker := os.Getenv("HEAD_LAB_WORKER")
	if worker == "" {
		t.Skip("native lab only")
	}
	if conf := os.Getenv("HEAD_LAB_CONFIG"); conf != "" {
		sandboxApplyForExec = func(p obsandbox.Profile, child string) error {
			found := false
			for i := range p.Paths {
				if p.Paths[i].Label == "reservation-worker" && p.Paths[i].Name == reservationWorkerPath && p.Paths[i].Perms == "rx" {
					p.Paths[i].Name = worker
					found = true
				}
			}
			if !found {
				return fmt.Errorf("missing original worker rule")
			}
			return obsandbox.ApplyForExec(p, child)
		}
		runReservationWorkerProcess = func(cid string, in io.Reader, out, diag io.Writer) error {
			cmd := exec.Command(worker, "-config", conf, cid)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, diag
			return cmd.Run()
		}
		os.Exit(runClientEntry(conf, []string{os.Getenv("HEAD_LAB_OP"), os.Getenv("HEAD_LAB_CLIENT")}, os.Stdin, os.Stdout, os.Stderr, os.Getenv, nil, nil))
	}
	owner, e := user.Current()
	if e != nil || owner.Username != "_filees-client" {
		t.Fatal("native acceptance requires the _filees-client role")
	}
	conf, results, repos := writeRepoPruneFixtureConfig(t)
	c, e := serverconfig.LoadFor(conf, serverconfig.SecretActivation)
	if e != nil {
		t.Fatal(e)
	}
	dir := filepath.Join(results, "reservation-projection")
	if e = os.MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	pub, private, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	key, e := ssh.NewPublicKey(pub)
	if e != nil {
		t.Fatal(e)
	}
	cid, realm, op := uuid.NewString(), uuid.NewString(), uuid.NewString()
	m, e := activation.New(c.Activation, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = m.Stage(onboarding.ActivationGrant{OperationID: op, DeployRequestID: uuid.NewString(), ClientID: cid, RealmID: realm, InstallationPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " fixture", InstallationFingerprint: ssh.FingerprintSHA256(key), ExpiresAt: time.Now().Add(time.Hour)}); e != nil {
		t.Fatal(e)
	}
	put := func(rel string, v any) {
		t.Helper()
		p := filepath.Join(c.Activation.ServiceWorkingCopy, rel)
		if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
			t.Fatal(e)
		}
		b, e := json.Marshal(v)
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(p, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	client := func(state string) {
		put("admin/clients/"+cid+".json", map[string]any{"schema": "filees.client-instance/v1", "client_id": cid, "realm_id": realm, "state": state})
	}
	client("active")
	put("admin/realms/"+realm+".json", map[string]any{"schema": "filees.realm/v1", "realm_id": realm, "state": "active"})
	v := clientview.View{Schema: clientview.Schema, ClientID: cid, RealmID: realm, ClientRole: "normal", ServerDisplayName: "Lab", Generation: 1, GeneratedAt: time.Now()}
	var ids []string
	for i := 0; i < 55; i++ {
		id := uuid.NewString()
		ids = append(ids, id)
		runRepoPruneCommand(t, c.Repositories.SVNAdminBinary, "create", filepath.Join(repos, id))
		put("admin/repositories/"+id+".json", map[string]any{"schema": repoworker.RepositorySchema, "repo_id": id, "owner_realm_id": realm, "state": "active"})
		v.Repositories = append(v.Repositories, clientview.Repository{RepoID: id, State: "active", Access: "rw", URL: "svn+ssh://_filees-data@example/" + id, DisplayName: id, OwnerRealmID: realm})
	}
	if _, e := clientview.StoreIfNewer(filepath.Join(c.Activation.ServiceWorkingCopy, "clients", cid, "view.json"), v); e != nil {
		t.Fatal(e)
	}
	sort.Strings(ids)
	req := v1.HeadRequest{Schema: v1.HeadSchema, Scope: v1.BatchScope(c.ServerID, v), IDs: ids}
	// The fixture replaces only sshd's authenticated exec dispatch. It cannot
	// start a shell or accept any command other than the standard state command.
	listener, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer listener.Close()
	_, hostPrivate, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	signer, e := ssh.NewSignerFromKey(hostPrivate)
	if e != nil {
		t.Fatal(e)
	}
	server := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() != reservationclient.ServiceUser || !bytes.Equal(k.Marshal(), key.Marshal()) {
			return nil, fmt.Errorf("invalid lab identity")
		}
		return nil, nil
	}}
	server.AddHostKey(signer)
	dirKey := t.TempDir()
	identity := filepath.Join(dirKey, "id")
	known := filepath.Join(dirKey, "known_hosts")
	block, e := ssh.MarshalPrivateKey(private, "")
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(identity, pem.EncodeToMemory(block), 0600); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(known, []byte(knownhosts.Line([]string{listener.Addr().String()}, signer.PublicKey())+"\n"), 0600); e != nil {
		t.Fatal(e)
	}
	host, portStr, e := net.SplitHostPort(listener.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	port, e := strconv.Atoi(portStr)
	if e != nil {
		t.Fatal(e)
	}
	transport, e := reservationclient.New(reservationclient.Config{Address: host, Port: port, IdentityFile: identity, KnownHosts: known, Timeout: 10 * time.Second})
	if e != nil {
		t.Fatal(e)
	}
	var connections, execs atomic.Int32
	handle := func(conn net.Conn) {
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(12 * time.Second))
		sc, channels, global, e := ssh.NewServerConn(conn, server)
		if e != nil {
			return
		}
		defer sc.Close()
		go ssh.DiscardRequests(global)
		for ch := range channels {
			if ch.ChannelType() != "session" {
				ch.Reject(ssh.UnknownChannelType, "session only")
				continue
			}
			channel, requests, e := ch.Accept()
			if e != nil {
				return
			}
			defer channel.Close()
			for request := range requests {
				var arg struct{ Command string }
				if request.Type != "exec" || ssh.Unmarshal(request.Payload, &arg) != nil || arg.Command != ClientReservationCommand {
					request.Reply(false, nil)
					continue
				}
				execs.Add(1)
				request.Reply(true, nil)
				cmd := exec.Command(os.Args[0], "-test.run=^TestNativeLabHead2469$")
				cmd.Env = append(os.Environ(), "SSH_ORIGINAL_COMMAND="+arg.Command, "HEAD_LAB_CONFIG="+conf, "HEAD_LAB_CLIENT="+cid, "HEAD_LAB_OP="+op)
				cmd.Stdin, cmd.Stdout, cmd.Stderr = channel, channel, channel.Stderr()
				status := uint32(0)
				if cmd.Run() != nil {
					status = 70
				}
				channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
				return
			}
		}
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			go handle(conn)
		}
	}()
	read := func(rev int64, active bool) {
		t.Helper()
		prev, n := connections.Load(), execs.Load()
		start := time.Now()
		r, e := transport.FetchHeads(t.Context(), req, c.ServerID, cid, realm)
		if e != nil {
			t.Fatal(e)
		}
		if connections.Load() != prev+1 || execs.Load() != n+1 {
			t.Fatal("expected one SSH connection and exec for 55 roots")
		}
		for i, row := range r.Entries {
			if !active {
				if row.Revision != nil || row.UUID != "" {
					t.Fatal("revoked access")
				}
				continue
			}
			want := int64(0)
			if i == 0 {
				want = rev
			}
			if row.Revision == nil || *row.Revision != want {
				t.Fatalf("row %d not r%d", i, want)
			}
		}
		t.Logf("55 roots: active=%t, expected first r%d, entry + worker elapsed %s", active, rev, time.Since(start))
	}
	read(0, true)
	runRepoPruneCommand(t, c.Activation.SVNBinary, "mkdir", "-m", "external", svnurl.File(filepath.Join(repos, ids[0]))+"/external")
	read(1, true)
	client("revoked")
	read(1, false)
}
