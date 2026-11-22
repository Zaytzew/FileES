package ipcclient

import (
	"context"

	contract "filees/pkg/contract/v1"
)

func (c *Client) RepoConflictReview(ctx context.Context, repoID string) (*contract.ConflictReview, error) {
	reply, err := c.do(ctx, contract.CmdRepoConflictReview, repoID, nil)
	if err != nil {
		return nil, err
	}
	var review contract.ConflictReview
	return &review, contract.DecodeResult(reply.Result, &review)
}
