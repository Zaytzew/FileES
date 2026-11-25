//go:build windows && native_svn_probe

package ipcserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"filees/internal/svnurl"
	"filees/pkg/client"
	"filees/pkg/commit"
	contract "filees/pkg/contract/v1"
)

type caseRenameNative interface {
	client.RemoteTreeMover
	ReceivedCaseShadow(context.Context, string, client.CaseShadowSelection) (string, int64, error)
	SettleReceivedCaseShadow(context.Context, string, client.CaseShadowSelection, int64, func() bool) error
	PlanCaseShadow(context.Context, string, client.CaseShadowSelection) (int64, error)
	FinishCaseShadow(context.Context, string, client.CaseShadowSelection, int64) error
	HistoryRepositoryUUID(context.Context, string) (string, error)
}

type caseResponseLost struct {
	client.Client
	caseRenameNative
	wc    string
	sends int
	t     *testing.T
}

func (c *caseResponseLost) RemoteTreeMove(ctx context.Context, m client.RemoteTreeMove) (*client.RemoteTreeReceipt, error) {
	c.sends++
	if !commit.HasPendingCaseRename(c.wc) {
		c.t.Fatal("editor entered without a durable decision")
	}
	_, err := c.caseRenameNative.RemoteTreeMove(ctx, m)
	if err != nil {
		return nil, err
	}
	return nil, errors.New("fixture: lost server confirmation")
}

func (c *caseResponseLost) FinishCaseShadow(context.Context, string, client.CaseShadowSelection, int64) error {
	return errors.New("fixture: disconnected before receipt inspection")
}

func TestCaseRenameIPCWithNativeSVNDecisionAndRestart(t *testing.T) {
	helper := os.Getenv("FILEES_SVN_PROBE")
	if !filepath.IsAbs(helper) {
		t.Fatal("absolute FILEES_SVN_PROBE required")
	}
	root := t.TempDir()
	repo, wc := filepath.Join(root, "repo"), filepath.Join(root, "wc")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(tool string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), tool, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture %s: %v %s", tool, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	must(os.WriteFile(first, []byte("first model"), 0600))
	must(os.WriteFile(second, []byte("second model"), 0600))
	run("svnadmin", "create", repo)
	u := svnurl.File(repo)
	run("svnmucc", "-m", "first", "put", first, u+"/CMP_PZT.dwg")
	run("svn", "checkout", u, wc, "--non-interactive")
	receiverWC := filepath.Join(root, "receiver")
	run("svn", "checkout", u, receiverWC, "--non-interactive")
	run("svnmucc", "-m", "second", "put", second, u+"/cmp_pzt.dwg")
	run("svn", "update", wc, "--non-interactive")
	run("svn", "update", receiverWC, "--non-interactive", "--accept", "postpone")
	must(os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700))
	must(os.WriteFile(filepath.Join(wc, "CMP_PZT.dwg"), []byte("first model locally edited"), 0600))
	cli := client.New(client.Options{NativeSVNPath: helper, SvnPath: filepath.Join(root, "not-installed.exe")})
	fault := &caseResponseLost{Client: cli, caseRenameNative: cli.(caseRenameNative), wc: wc, t: t}
	newDaemon := func(c client.Client) (*Server, *RepoState, *commit.Service) {
		server := New(t.TempDir())
		server.RegisterActivation(contract.ActivationStatus{ServerID: "lab", RealmID: "owner", ClientRole: contract.ClientRoleNormal})
		repo := server.RegisterRepoAccess("job", u, wc, "lab", "rw")
		svc := &commit.Service{Cli: c, RepoURL: u, UUID: "fixture-client"}
		svc.BindWorkingCopy("job", wc)
		repo.SetConflictReview(svc.ReviewConflicts)
		repo.SetCaseRename(svc.CaseRename)
		return server, repo, svc
	}
	daemon, projected, svc := newDaemon(fault)
	call := func(cmd string, payload any) contract.Response {
		t.Helper()
		raw, err := json.Marshal(payload)
		must(err)
		return daemon.dispatch(contract.Request{Protocol: contract.Protocol, Command: cmd, RepoID: "job",
			RequestID: "fixture", ClientID: "fixture", Payload: raw})
	}
	requireOK := func(resp contract.Response, into any) {
		t.Helper()
		if resp.Status != contract.StatusOK {
			t.Fatalf("IPC refused: %+v", resp.Error)
		}
		must(contract.DecodeResult(resp.Result, into))
	}
	planReq := contract.CaseRenameRequest{Action: "plan", Path: "cmp_pzt.dwg", NewName: "cmp_pzt-import.dwg"}
	newPlan := func() contract.CaseRenameResult {
		t.Helper()
		var plan contract.CaseRenameResult
		requireOK(call(contract.CmdRepoCaseRename, planReq), &plan)
		if plan.State != "planned" || plan.PlanID == "" || plan.BaseRevision != 2 || plan.Sibling != "CMP_PZT.dwg" {
			t.Fatalf("wrong plan: %+v", plan)
		}
		return plan
	}
	var review contract.ConflictReview
	requireOK(call(contract.CmdRepoConflictReview, nil), &review)
	if !review.CaseRenameAvailable || review.Total != 1 || review.CaseRenamePending {
		t.Fatalf("wrong review: %+v", review)
	}
	var initial contract.CaseRenameResult
	requireOK(call(contract.CmdRepoCaseRename, contract.CaseRenameRequest{Action: "discover", Path: planReq.Path}), &initial)
	if initial.State != "needs_name" || initial.Source != planReq.Path || initial.PlanID != "" {
		t.Fatalf("ordinary collision diverted into local reconciliation: %+v", initial)
	}
	plan := newPlan()
	if commit.HasPendingCaseRename(wc) || fault.sends != 0 {
		t.Fatal("preview changed data")
	}
	// The live authorization changes after the user has agreed, before send.
	svc.CheckPublication = func(context.Context) error { projected.SetProjection(u, "r"); return nil }
	if r := call(contract.CmdRepoCaseRename, contract.CaseRenameRequest{Action: "apply", PlanID: plan.PlanID}); r.Status == contract.StatusOK ||
		fault.sends != 0 || commit.HasPendingCaseRename(wc) {
		t.Fatal("revoked grant allowed send or journal", r)
	}
	projected.SetProjection(u, "rw")
	svc.CheckPublication = nil
	run("svn", "lock", "--non-interactive", "-m", "fixture lock", u+"/cmp_pzt.dwg")
	plan = newPlan()
	if r := call(contract.CmdRepoCaseRename, contract.CaseRenameRequest{Action: "apply", PlanID: plan.PlanID}); r.Status == contract.StatusOK ||
		commit.HasPendingCaseRename(wc) || run("svnlook", "youngest", repo) != "2" {
		t.Fatal("locked path was not safely refused before the SVN editor", r)
	}
	run("svn", "unlock", "--non-interactive", u+"/cmp_pzt.dwg")
	fault.sends = 0 // the known refusal above had no server editor or effect
	plan = newPlan()
	apply := contract.CaseRenameRequest{Action: "apply", PlanID: plan.PlanID}
	var result contract.CaseRenameResult
	requireOK(call(contract.CmdRepoCaseRename, apply), &result)
	if result.State != "pending" || !projected.Snapshot().CaseRenamePending || fault.sends != 1 {
		t.Fatalf("lost result was not retained: %+v sends=%d", result, fault.sends)
	}
	// A different installation only receives the move. It has no sender
	// journal and must never need the sender's operation ID or a new commit.
	senderWC := wc
	wc = receiverWC
	must(os.MkdirAll(filepath.Join(wc, ".filees", "state"), 0700))
	must(os.WriteFile(filepath.Join(wc, "CMP_PZT.dwg"), []byte("receiver edit"), 0600))
	run("svn", "update", "--non-interactive", "--accept", "postpone", "-r", "3", wc)
	daemon, _, _ = newDaemon(cli)
	lookup := contract.CaseRenameRequest{Action: "discover", Path: "cmp_pzt.dwg"}
	var received contract.CaseRenameResult
	requireOK(call(contract.CmdRepoCaseRename, lookup), &received)
	if received.State != "received" || received.Source != lookup.Path || received.Destination != planReq.NewName ||
		received.Sibling != "CMP_PZT.dwg" || received.BaseRevision != 3 || received.PlanID == "" || commit.HasPendingCaseRename(wc) {
		t.Fatalf("wrong received plan: %+v", received)
	}
	if r := call(contract.CmdRepoCaseRename, contract.CaseRenameRequest{Action: "apply", PlanID: received.PlanID}); r.Status == contract.StatusOK {
		t.Fatal("local plan authorized a server operation")
	}
	settle := contract.CaseRenameRequest{Action: "settle_received", PlanID: received.PlanID}
	dest := filepath.Join(wc, planReq.NewName)
	must(os.WriteFile(dest, []byte("new local edit"), 0600))
	if r := call(contract.CmdRepoCaseRename, settle); r.Status == contract.StatusOK {
		t.Fatal("edited destination accepted")
	}
	must(os.WriteFile(dest, []byte("second model"), 0600))
	requireOK(call(contract.CmdRepoCaseRename, lookup), &received)
	settle.PlanID = received.PlanID
	requireOK(call(contract.CmdRepoCaseRename, settle), &result)
	review = contract.ConflictReview{}
	requireOK(call(contract.CmdRepoConflictReview, nil), &review)
	if result.State != "completed" || review.Total != 0 || commit.HasPendingCaseRename(wc) ||
		run("svnlook", "youngest", repo) != "3" {
		t.Fatalf("unexpected receiver outcome: %+v %+v", result, review)
	}
	for name, want := range map[string]string{"CMP_PZT.dwg": "receiver edit", planReq.NewName: "second model"} {
		got, err := os.ReadFile(filepath.Join(wc, name))
		if err != nil || string(got) != want {
			t.Fatalf("receiver changed %s: %q %v", name, got, err)
		}
	}
	wc = senderWC
	// New daemon, empty RAM: it can inspect the retained decision but never
	// replay Apply. The native engine verifies the actual commit via history.
	daemon, projected, _ = newDaemon(cli)
	if r := call(contract.CmdRepoCaseRename, apply); r.Status == contract.StatusOK {
		t.Fatal("restart reused consent")
	}
	review = contract.ConflictReview{}
	requireOK(call(contract.CmdRepoConflictReview, nil), &review)
	if !review.CaseRenamePending {
		t.Fatal("no resume affordance after restart")
	}
	requireOK(call(contract.CmdRepoCaseRename, contract.CaseRenameRequest{Action: "resume"}), &result)
	if result.State != "completed" || projected.Snapshot().CaseRenamePending || fault.sends != 1 ||
		run("svnlook", "youngest", repo) != "3" {
		t.Fatalf("resume duplicated send or did not finish: %+v", result)
	}
	status := run("svn", "status", wc)
	if strings.Contains(status, "Tree conflicts") || strings.Contains(status, "cmp_pzt.dwg") {
		t.Fatalf("conflict remains: %s", status)
	}
	for name, want := range map[string]string{"CMP_PZT.dwg": "first model locally edited", "cmp_pzt-import.dwg": "second model"} {
		b, err := os.ReadFile(filepath.Join(wc, name))
		if err != nil || string(b) != want {
			t.Fatalf("content of %s changed: %q %v", name, b, err)
		}
	}
}
