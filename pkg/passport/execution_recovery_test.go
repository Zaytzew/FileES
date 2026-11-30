package passport

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filees/pkg/client"
	control "filees/pkg/control/v1"
)

type executionTestTransport func(context.Context, control.Ticket) (control.Result, error)

type policyCloseClient struct {
	*pendingClient
	path     string
	proof    *client.LockReleaseReceipt
	releases int
}

func (c *policyCloseClient) ReleaseLock(_ context.Context, _ string, path, token string) (*client.LockReleaseReceipt, string, error) {
	c.releases++
	if path != c.path || token != "original-token" {
		return nil, "", errors.New("wrong release binding")
	}
	return c.proof, "", nil
}

func TestFreePolicyClosesTwoOldIntentsOnlyOnBoundReceipts(t *testing.T) {
	f := newPendingFixture(t)
	wc := f.backend.WC
	if err := os.Mkdir(filepath.Join(wc, ".svn"), 0700); err != nil {
		t.Fatal(err)
	}
	c := &policyCloseClient{pendingClient: f.cli, path: filepath.Join(wc, "old.dmp")}
	f.backend.SVNBackend.Client = c
	f.backend.FenceAcquisitions = true
	f.cli.denyLock = true
	var original control.Ticket
	valid := false
	f.backend.Transport = executionTestTransport(func(_ context.Context, ticket control.Ticket) (control.Result, error) {
		var p control.PassportExecutionPayload
		if err := control.DecodePayload(ticket.Payload, &p); err != nil {
			t.Fatal(err)
		}
		state := "armed"
		switch ticket.Type {
		case control.TicketArmPassportAcquisition:
			if original.OperationID != "" {
				t.Fatal("second acquire")
			}
			original = ticket
		case control.TicketSettlePassportAcquisition:
			var prior control.PassportExecutionPayload
			if control.DecodePayload(original.Payload, &prior) != nil || ticket.OperationID != original.OperationID || ticket.RequestID != original.RequestID || p != prior {
				t.Fatal("changed ticket")
			}
			state = "closed"
			if !valid {
				p.Path = "unrelated.txt"
			}
		default:
			t.Fatalf("unexpected operation %v", ticket.Type)
		}
		return control.NewSuccessResult(ticket.OperationID, ticket.RequestID, ticket.Type, control.PassportExecutionResult{RepoID: p.RepoID, Path: p.Path, Comment: p.Comment, State: state}, f.now)
	})
	m := f.open(t)
	if _, _, err := m.Acquire(t.Context(), []string{f.path}, f.realm); err == nil {
		t.Fatal("missing locking intent")
	}
	m.passports[c.path] = Passport{State: StateReleasing, Path: c.path, PassportID: "old", InstanceUID: f.instance, FencingToken: "original-token"}
	if err := m.saveLocked(); err != nil {
		t.Fatal(err)
	}
	reopen := func() *Manager { m := f.open(t); m.cfg.WorkingCopy = wc; return m }
	m = reopen()
	if err := m.CloseRecordedIntents(t.Context()); err == nil || len(reopen().Snapshot()) != 2 || c.unlocks != 0 {
		t.Fatal("missing release proof or mismatched settlement was accepted")
	}
	valid = true
	c.proof = &client.LockReleaseReceipt{Token: "someone-elses-token", State: "released"}
	if err := reopen().CloseRecordedIntents(t.Context()); err == nil || len(reopen().Snapshot()) != 1 || CheckSettledStore(f.store) == nil {
		t.Fatal("other token removed fence or confirmed settlement was lost")
	}
	c.proof = &client.LockReleaseReceipt{Token: "original-token", State: "not-held"}
	if err := reopen().CloseRecordedIntents(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := reopen().CloseRecordedIntents(t.Context()); err != nil || CheckSettledStore(f.store) != nil || c.locks != 1 || c.unlocks != 0 || c.releases != 3 {
		t.Fatal("replayed, bypassed or stranded an intent")
	}
}

func (f executionTestTransport) Exchange(ctx context.Context, t control.Ticket) (control.Result, error) {
	return f(ctx, t)
}

func TestExecutionRecoveryDoesNotReplayLockAfterRestart(t *testing.T) {
	for _, loseSettlement := range []bool{false, true} {
		t.Run(map[bool]string{false: "closed", true: "lost-settlement"}[loseSettlement], func(t *testing.T) {
			f := newPendingFixture(t)
			f.backend.FenceAcquisitions = true
			f.cli.denyLock = true
			arms, settles := 0, 0
			var original control.Ticket
			f.backend.Transport = executionTestTransport(func(ctx context.Context, ticket control.Ticket) (control.Result, error) {
				var p control.PassportExecutionPayload
				if err := control.DecodePayload(ticket.Payload, &p); err != nil {
					return control.Result{}, err
				}
				state := "armed"
				switch ticket.Type {
				case control.TicketArmPassportAcquisition:
					arms++
					original = ticket
				case control.TicketSettlePassportAcquisition:
					settles++
					state = "closed"
					var prior control.PassportExecutionPayload
					if err := control.DecodePayload(original.Payload, &prior); err != nil {
						t.Fatal(err)
					}
					if original.OperationID != ticket.OperationID || original.RequestID != ticket.RequestID || prior != p {
						t.Fatal("settlement changed attempt")
					}
					if loseSettlement && settles == 1 {
						return control.Result{}, errors.New("lost reply")
					}
				default:
					t.Fatalf("unexpected ticket %s", ticket.Type)
				}
				return control.NewSuccessResult(ticket.OperationID, ticket.RequestID, ticket.Type, control.PassportExecutionResult{RepoID: p.RepoID, Path: p.Path, Comment: p.Comment, State: state}, f.now)
			})
			m := f.open(t)
			if _, _, err := m.Acquire(t.Context(), []string{f.path}, f.realm); err == nil {
				t.Fatal("failed acquire succeeded")
			}
			m = f.open(t)
			if _, _, err := m.Acquire(t.Context(), []string{f.path}, f.realm); err == nil {
				t.Fatal("settlement must end this acquisition with refusal")
			}
			if loseSettlement {
				p := m.passports[f.path]
				if p.Pending == nil || p.Pending.Stage != "settling" {
					t.Fatal("closing direction not durable")
				}
				f.now = f.now.Add(-time.Hour)
				m = f.open(t)
				if _, _, err := m.Acquire(t.Context(), []string{f.path}, f.realm); err == nil {
					t.Fatal("settlement unexpectedly acquired")
				}
			}
			if len(m.passports) != 0 || arms != 1 || f.cli.locks != 1 || f.cli.unlocks != 0 {
				t.Fatalf("unsafe recovery: passports=%v arms=%d locks=%d unlocks=%d", m.passports, arms, f.cli.locks, f.cli.unlocks)
			}
		})
	}
}

func TestExecutionRecoveryRejectsUnboundClosedReceipt(t *testing.T) {
	f := newPendingFixture(t)
	f.backend.FenceAcquisitions = true
	f.cli.denyLock = true
	f.backend.Transport = executionTestTransport(func(ctx context.Context, ticket control.Ticket) (control.Result, error) {
		var p control.PassportExecutionPayload
		if err := control.DecodePayload(ticket.Payload, &p); err != nil {
			return control.Result{}, err
		}
		state := "armed"
		if ticket.Type == control.TicketSettlePassportAcquisition {
			state = "closed"
			p.Path = "other.txt"
		}
		return control.NewSuccessResult(ticket.OperationID, ticket.RequestID, ticket.Type, control.PassportExecutionResult{RepoID: p.RepoID, Path: p.Path, Comment: p.Comment, State: state}, f.now)
	})
	m := f.open(t)
	_, _, _ = m.Acquire(t.Context(), []string{f.path}, f.realm)
	m = f.open(t)
	_, _, err := m.Acquire(t.Context(), []string{f.path}, f.realm)
	if err == nil || len(m.passports) != 1 || m.passports[f.path].Pending.Stage != "settling" || f.cli.locks != 1 {
		t.Fatal("unbound receipt removed fence or replayed lock")
	}
}
