package passport

import (
	"context"
	"errors"
	"testing"
	"time"

	"filees/pkg/client"
	control "filees/pkg/control/v1"
	"filees/pkg/errcat"
	"github.com/google/uuid"
)

func TestRefusedPrepareCancelsWithoutWaitingForNewTTL(t *testing.T) {
	for _, loseCancel := range []bool{false, true} {
		t.Run(map[bool]string{false: "confirmed", true: "lost-cancel-reply"}[loseCancel], func(t *testing.T) {
			f := newPendingFixture(t)
			m := f.open(t)
			first := f.acquire(t, m)
			prepares := 0
			f.backend.Transport = executionTestTransport(func(ctx context.Context, ticket control.Ticket) (control.Result, error) {
				if ticket.Type != control.TicketPreparePassportReplacement {
					return f.transport.Exchange(ctx, ticket)
				}
				prepares++
				return control.NewErrorResult(ticket.OperationID, ticket.RequestID, ticket.Type,
					control.ErrorBody{Code: string(errcat.CodePassportDenied), Message: string(errcat.KeyPassportDenied)}, f.now)
			})
			m = f.open(t)
			f.now = first.ExpiresAt.Add(-time.Second)
			f.transport.loseCancel = loseCancel
			if err := m.Heartbeat(t.Context()); err == nil {
				t.Fatal("refusal acknowledged as renewal")
			}
			if prepares != 1 || f.transport.cancels != 1 || f.cli.locks != 1 || f.cli.unlocks != 0 {
				t.Fatal("definitive refusal did not use immediate cancellation, or touched the lock")
			}
			if !loseCancel {
				if len(f.open(t).Snapshot()) != 0 {
					t.Fatal("refused prepare remains pending until TTL")
				}
				return
			}
			if p := m.Snapshot()[0]; p.Pending == nil || p.Pending.Stage != "canceling" {
				t.Fatal("lost cancellation lost its durable direction")
			}
			f.transport.loseCancel = false
			f.now = f.now.Add(-time.Hour)
			m = f.open(t)
			if err := m.Heartbeat(t.Context()); err == nil {
				t.Fatal("cancellation reported renewal")
			}
			if len(f.open(t).Snapshot()) != 0 || prepares != 1 || f.transport.cancels != 2 || f.cli.locks != 1 {
				t.Fatal("restart repeated denied preparation or acquisition")
			}
		})
	}
}

func TestUnboundDeniedPrepareRemainsUncertain(t *testing.T) {
	f := newPendingFixture(t)
	m := f.open(t)
	f.acquire(t, m)
	f.backend.Transport = executionTestTransport(func(context.Context, control.Ticket) (control.Result, error) {
		return control.Result{}, errcat.New(errcat.KeyPassportDenied, nil, errors.New("transport uncertainty"))
	})
	m = f.open(t)
	f.now = f.now.Add(11 * time.Minute)
	if err := m.Heartbeat(t.Context()); err == nil {
		t.Fatal("transport error acknowledged")
	}
	if m.Snapshot()[0].Pending.Stage != "prepare" || f.transport.cancels != 0 {
		t.Fatal("unbound error closed uncertain preparation")
	}
}

func TestRefusedPrepareFencesExecutionAndPreservesForeignLock(t *testing.T) {
	for _, mode := range []string{"confirmed", "lost-settlement", "unbound-cancellation"} {
		t.Run(mode, func(t *testing.T) {
			f := newPendingFixture(t)
			m := f.open(t)
			first := f.acquire(t, m)
			f.backend.FenceAcquisitions = true
			prepares, settles, cancels := 0, 0, 0
			foreignToken := "newer-foreign-lock"
			f.backend.Transport = executionTestTransport(func(ctx context.Context, ticket control.Ticket) (control.Result, error) {
				switch ticket.Type {
				case control.TicketPreparePassportReplacement:
					prepares++
					// Another installation won the path. Our cancellation must not
					// remove its newer token or retry acquiring our former lock.
					f.cli.remote = &client.LockInfo{Token: foreignToken, Owner: "other-installation", Comment: "foreign"}
					return control.NewErrorResult(ticket.OperationID, ticket.RequestID, ticket.Type, control.ErrorBody{Code: string(errcat.CodePassportDenied), Message: string(errcat.KeyPassportDenied)}, f.now)
				case control.TicketExpirePassportPath, control.TicketSettlePassportAcquisition:
					var p control.PassportExecutionPayload
					if err := control.DecodePayload(ticket.Payload, &p); err != nil {
						return control.Result{}, err
					}
					state := "checked"
					if ticket.Type == control.TicketSettlePassportAcquisition {
						settles++
						state = "closed"
						if mode == "lost-settlement" && settles == 1 {
							return control.Result{}, errors.New("lost settlement reply")
						}
					}
					return control.NewSuccessResult(ticket.OperationID, ticket.RequestID, ticket.Type, control.PassportExecutionResult{RepoID: p.RepoID, Path: p.Path, Comment: p.Comment, State: state}, f.now)
				case control.TicketCancelPassportPreparation:
					cancels++
					var p control.CancelPassportPreparationPayload
					if err := control.DecodePayload(ticket.Payload, &p); err != nil {
						return control.Result{}, err
					}
					requestID := p.Preparation.RequestID
					if mode == "unbound-cancellation" && cancels == 1 {
						requestID = uuid.NewString()
					}
					return control.NewSuccessResult(ticket.OperationID, ticket.RequestID, ticket.Type, control.CancelPassportPreparationResult{PreparationOperationID: p.Preparation.OperationID, PreparationRequestID: requestID, State: "canceled"}, f.now)
				default:
					t.Fatalf("refusal unexpectedly armed/acquired: %s", ticket.Type)
					return control.Result{}, errors.New("unexpected request")
				}
			})
			m = f.open(t)
			f.now = first.ExpiresAt.Add(-time.Minute)
			if err := m.Heartbeat(t.Context()); err == nil {
				t.Fatal("refusal acknowledged")
			}
			if mode != "confirmed" {
				if p := m.Snapshot()[0]; p.Pending == nil || p.Pending.Stage != "canceling" {
					t.Fatal("unconfirmed close lost durable fence")
				}
				m = f.open(t)
				if err := m.Heartbeat(t.Context()); err == nil {
					t.Fatal("recovery reported acquisition")
				}
			}
			if len(f.open(t).Snapshot()) != 0 || prepares != 1 || settles < 1 || cancels < 1 || f.cli.locks != 1 || f.cli.unlocks != 0 || f.cli.remote.Token != foreignToken {
				t.Fatal("recovery retried acquisition or touched the foreign token")
			}
		})
	}
}
