package controlclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	control "filees/pkg/control/v1"
	"filees/pkg/errcat"
)

type Exchanger interface {
	Exchange(context.Context, control.Ticket) (control.Result, error)
}

// Only a validated, request-bound terminal receipt produces this marker.
// A transport error (even one carrying the same catalog code) is NOT proof.
type preparationFailure struct {
	cause   error
	request string
	key     errcat.Key
}

func (e *preparationFailure) Error() string { return e.cause.Error() }
func (e *preparationFailure) Unwrap() error { return e.cause }

func IsAbortedPreparation(err error, ticket control.Ticket) bool {
	return matchesPreparationFailure(err, ticket, errcat.KeyPassportAborted)
}

// IsRefusedPreparation recognizes only a validated refusal for this exact
// preparation. It permits cancellation, NOT forgetting an uncertain intent or
// acquiring a new lock. A transport/catalog error alone grants neither action.
func IsRefusedPreparation(err error, ticket control.Ticket) bool {
	return matchesPreparationFailure(err, ticket, errcat.KeyPassportDenied, errcat.KeyPassportStale)
}

func matchesPreparationFailure(err error, ticket control.Ticket, keys ...errcat.Key) bool {
	var receipt *preparationFailure
	raw, marshalErr := json.Marshal(ticket)
	if marshalErr != nil || !errors.As(err, &receipt) || receipt.request != string(raw) {
		return false
	}
	for _, key := range keys {
		if receipt.key == key {
			return true
		}
	}
	return false
}

// PreparePassportReplacement reuses the pinned control-v1 transport. The
// caller must persist and retry the SAME ticket after transport uncertainty;
// this function never mints a fresh operation or acquires/forces an SVN lock.
func PreparePassportReplacement(ctx context.Context, transport Exchanger, ticket control.Ticket) error {
	if transport == nil {
		return errcat.New(errcat.KeyPassportUnavailable, nil, nil)
	}
	if err := ticket.Validate(); err != nil {
		return err
	}
	if ticket.Type != control.TicketPreparePassportReplacement {
		return errors.New("not a passport preparation ticket")
	}
	var p control.PreparePassportReplacementPayload
	if err := control.DecodePayload(ticket.Payload, &p); err != nil {
		return err
	}
	result, err := transport.Exchange(ctx, ticket)
	if err != nil {
		return err
	}
	if err := result.Validate(); err != nil {
		return err
	}
	if result.OperationID != ticket.OperationID || result.RequestID != ticket.RequestID || result.Type != ticket.Type {
		return errors.New("passport preparation response mismatch")
	}
	if result.Status != control.ResultOK {
		spec, ok := errcat.ByPair(errcat.Code(result.Error.Code), errcat.Key(result.Error.Message))
		if ok {
			fault := errcat.Of(spec.Code, spec.Key, nil, nil)
			if spec.Key == errcat.KeyPassportAborted || spec.Key == errcat.KeyPassportDenied || spec.Key == errcat.KeyPassportStale {
				raw, err := json.Marshal(ticket)
				if err != nil {
					return err
				}
				return &preparationFailure{cause: fault, request: string(raw), key: spec.Key}
			}
			return fault
		}
		// Alpha keeps an unknown response visible instead of hiding catalog gaps.
		return fmt.Errorf("passport preparation failed: %s: %s", result.Error.Code, result.Error.Message)
	}
	var receipt control.PreparePassportReplacementResult
	if err := control.DecodePayload(result.Result, &receipt); err != nil {
		return err
	}
	if receipt.RepoID != p.RepoID || receipt.Path != p.Path || receipt.ObservedLockID != p.ObservedLockID {
		return errors.New("passport preparation receipt does not match requested token/path")
	}
	return nil
}
