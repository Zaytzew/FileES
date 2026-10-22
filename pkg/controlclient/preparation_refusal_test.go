package controlclient

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	control "filees/pkg/control/v1"
	"filees/pkg/errcat"
	"github.com/google/uuid"
)

func TestRefusedPreparationRequiresExactValidatedReceipt(t *testing.T) {
	ticket, err := control.NewTicket(uuid.NewString(), uuid.NewString(), control.TicketPreparePassportReplacement, uuid.NewString(), control.PreparePassportReplacementPayload{RepoID: uuid.NewString(), Path: "doc", ObservedLockID: "old-token", PassportID: uuid.NewString(), InstanceUID: uuid.NewString(), Mode: "renew"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"denied", "stale", "transport", "other-request", "other-operation", "other-type", "other-key", "unavailable", "unknown-code"} {
		t.Run(mode, func(t *testing.T) {
			x := passportExchange(func(context.Context, control.Ticket) (control.Result, error) {
				if mode == "transport" {
					return control.Result{}, errcat.New(errcat.KeyPassportDenied, nil, nil)
				}
				body := control.ErrorBody{Code: string(errcat.CodePassportDenied), Message: string(errcat.KeyPassportDenied)}
				switch mode {
				case "stale":
					body.Code, body.Message = string(errcat.CodePassportStale), string(errcat.KeyPassportStale)
				case "other-key":
					body.Message = string(errcat.KeyPassportUncertain)
				case "unavailable":
					body.Code, body.Message = string(errcat.CodePassportUnavailable), string(errcat.KeyPassportUnavailable)
				case "unknown-code":
					body.Code = "LOCK-9999"
				}
				r, err := control.NewErrorResult(ticket.OperationID, ticket.RequestID, ticket.Type, body, time.Now())
				switch mode {
				case "other-request":
					r.RequestID = uuid.NewString()
				case "other-operation":
					r.OperationID = uuid.NewString()
				case "other-type":
					r.Type = control.TicketCancelPassportPreparation
				}
				return r, err
			})
			err := PreparePassportReplacement(t.Context(), x, ticket)
			valid := mode == "denied" || mode == "stale"
			if err == nil || IsRefusedPreparation(err, ticket) != valid || IsAbortedPreparation(err, ticket) {
				t.Fatal("invalid refusal proof", err)
			}
			if valid {
				var fault errcat.Fault
				if !errors.As(err, &fault) {
					t.Fatal("catalog identity lost")
				}
				other := ticket
				other.ClientID = uuid.NewString()
				if IsRefusedPreparation(err, other) {
					t.Fatal("refusal reused across actors")
				}
				other = ticket
				var payload control.PreparePassportReplacementPayload
				if err := control.DecodePayload(ticket.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				payload.Path = "another-doc"
				other.Payload, _ = json.Marshal(payload)
				if IsRefusedPreparation(err, other) {
					t.Fatal("refusal reused for changed payload")
				}
			}
		})
	}
}
