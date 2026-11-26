package reservationclient

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	v1 "filees/pkg/reservation/v1"
	"golang.org/x/crypto/ssh"
)

func (c *Client) FetchHeads(ctx context.Context, req v1.HeadRequest, server, client, realm string) (v1.HeadResponse, error) {
	if err := req.Validate(); err != nil {
		return v1.HeadResponse{}, err
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return v1.HeadResponse{}, err
	}
	raw, err = c.exchange(ctx, raw, v1.HeadResponseBytes)
	var exit *ssh.ExitError
	if err != nil && ctx.Err() == nil && errors.As(err, &exit) {
		// The forced SSH entry maps a worker's data error (65) to its own
		// software error (70). Match the entire authenticated diagnostic.
		msg, ok := strings.CutPrefix(strings.TrimSpace(err.Error()), "reservation worker failed: "+exit.Error()+": ")
		const trailer = "\nfilees-client-entry reservation: exit status 65"
		if ok && exit.ExitStatus() == 70 {
			msg, ok = strings.CutSuffix(msg, trailer)
		}
		if ok && (exit.ExitStatus() == 65 || exit.ExitStatus() == 70) &&
			(msg == `serving-state request parse: json: unknown field "scope"` || msg == "serving-state request parse: reservation request schema mismatch") {
			return v1.HeadResponse{}, ErrBatchUnsupported
		}
	}
	if err != nil {
		return v1.HeadResponse{}, err
	}
	return v1.ParseHeadResponse(raw, req, server, client, realm)
}
