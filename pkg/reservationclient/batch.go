package reservationclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	reservationv1 "filees/pkg/reservation/v1"
	"golang.org/x/crypto/ssh"
)

var ErrBatchUnsupported = errors.New("server does not support reservation batches")

// Only an authenticated, explicit legacy item-size refusal permits a
// bounded per-item read. It never authorizes stale data or a larger response.
var ErrBatchItemTooLarge = errors.New("legacy reservation batch item exceeds limit")

// FetchPagedBatch is explicit capability negotiation. Only an old schema
// rejection permits the caller to try v1; transport/authority failures do not.
func (c *Client) FetchPagedBatch(ctx context.Context, req reservationv1.BatchRequest) (reservationv1.BatchResponse, error) {
	if req.Schema != reservationv1.BatchPagedSchema {
		return reservationv1.BatchResponse{}, errors.New("paged reservation schema required")
	}
	return c.FetchBatch(ctx, req)
}

func (c *Client) FetchBatch(ctx context.Context, req reservationv1.BatchRequest) (reservationv1.BatchResponse, error) {
	if err := req.Validate(); err != nil {
		return reservationv1.BatchResponse{}, err
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return reservationv1.BatchResponse{}, err
	}
	if len(raw) > reservationv1.BatchMaxRequestBytes {
		return reservationv1.BatchResponse{}, errors.New("reservation batch request exceeds limit")
	}
	response, err := c.exchange(ctx, raw, reservationv1.BatchMaxResponseBytes)
	var exit *ssh.ExitError
	if ctx.Err() == nil && req.Schema == reservationv1.BatchSchema && errors.As(err, &exit) && exit.ExitStatus() == 70 && strings.Contains(err.Error(), "reservation batch: reservation batch item exceeds limit") {
		return reservationv1.BatchResponse{}, fmt.Errorf("%w: %w", ErrBatchItemTooLarge, err)
	}
	if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && errors.As(err, &exit) && (strings.Contains(err.Error(), "reservation request schema mismatch") || strings.Contains(err.Error(), `json: unknown field "scope"`)) {
		return reservationv1.BatchResponse{}, ErrBatchUnsupported
	}
	if err != nil {
		return reservationv1.BatchResponse{}, err
	}
	return reservationv1.ParseBatchResponse(response)
}
