package main

import (
	"context"
	"errors"
	"filees/internal/gui/actions"
	contract "filees/pkg/contract/v1"
)

type intentResolutionClient interface {
	RepoIntentPlan(context.Context, string) (*contract.IntentPlan, error)
	RepoIntentApply(context.Context, string, string, string) (*contract.IntentApplyResult, error)
	RepoCommitRecoveryPlan(context.Context, string) (*contract.CommitRecoveryPlan, error)
	RepoCommitRecoveryApply(context.Context, string, string, string) (*contract.CommitRecoveryApplyResult, error)
}

func (a intentResolverAdapter) PlanCommitRecovery(ctx context.Context, repoID string) (*actions.CommitRecoveryPlan, error) {
	plan, err := a.client.RepoCommitRecoveryPlan(ctx, repoID)
	if err != nil {
		return nil, err
	}
	if plan == nil || plan.RepoID != repoID {
		return nil, errors.New("invalid commit recovery plan response")
	}
	return &actions.CommitRecoveryPlan{
		PlanID: plan.PlanID, RepoID: plan.RepoID, TransactionID: plan.TransactionID,
		Choice: plan.Choice, FirstRevision: plan.FirstRevision, HeadRevision: plan.HeadRevision,
		Paths:     append([]string(nil), plan.Paths...),
		Conflicts: append([]string(nil), plan.Conflicts...), ConflictCopy: plan.ConflictCopy,
		Archive: plan.Archive,
	}, nil
}

func (a intentResolverAdapter) ApplyCommitRecovery(ctx context.Context, repoID, planID, choice string) error {
	result, err := a.client.RepoCommitRecoveryApply(ctx, repoID, planID, choice)
	if err != nil {
		return err
	}
	if result == nil || result.PlanID != planID || (choice == contract.CommitRecoveryRebuild && result.State != "rebuilt") || (choice != contract.CommitRecoveryRebuild && result.State != "queued") {
		return errors.New("invalid commit recovery response")
	}
	return nil
}

type intentResolverAdapter struct{ client intentResolutionClient }

func (a intentResolverAdapter) ReviewConflicts(ctx context.Context, repoID string) (actions.ConflictReview, error) {
	reader, ok := a.client.(interface {
		RepoConflictReview(context.Context, string) (*contract.ConflictReview, error)
	})
	if !ok {
		return actions.ConflictReview{}, errors.ErrUnsupported
	}
	reply, err := reader.RepoConflictReview(ctx, repoID)
	if err != nil {
		return actions.ConflictReview{}, err
	}
	if reply == nil || reply.RepoID != repoID || reply.Total < len(reply.Conflicts) || len(reply.Conflicts) > 16 {
		return actions.ConflictReview{}, errors.New("invalid conflict review")
	}
	result := actions.ConflictReview{Total: reply.Total, CaseRenameAvailable: reply.CaseRenameAvailable, CaseRenamePending: reply.CaseRenamePending}
	for _, row := range reply.Conflicts {
		result.Rows = append(result.Rows, actions.ConflictReviewRow{Path: row.Path, Kind: row.Kind, CaseSibling: row.CaseSibling})
	}
	return result, nil
}

func (a intentResolverAdapter) CaseRename(ctx context.Context, repoID string, req actions.CaseRenameRequest) (*actions.CaseRenameResult, error) {
	c, ok := a.client.(interface {
		RepoCaseRename(context.Context, string, contract.CaseRenameRequest) (*contract.CaseRenameResult, error)
	})
	if !ok {
		return nil, errors.ErrUnsupported
	}
	reply, err := c.RepoCaseRename(ctx, repoID, contract.CaseRenameRequest(req))
	if err != nil || reply == nil {
		return nil, err
	}
	result := actions.CaseRenameResult(*reply)
	return &result, nil
}

func (a intentResolverAdapter) PlanIntents(ctx context.Context, repoID string) (*actions.IntentResolutionPlan, error) {
	plan, err := a.client.RepoIntentPlan(ctx, repoID)
	if err != nil {
		return nil, err
	}
	if plan == nil || plan.RepoID != repoID {
		return nil, errors.New("invalid intent plan response")
	}
	result := &actions.IntentResolutionPlan{ID: plan.PlanID, RepoID: plan.RepoID, Choice: plan.Choice}
	for _, p := range plan.Paths {
		result.Paths = append(result.Paths, actions.IntentResolutionPath{Path: p.Path, Operation: p.Operation, Size: p.Size})
	}
	return result, nil
}
func (a intentResolverAdapter) ApplyIntents(ctx context.Context, repoID, planID, choice string) error {
	result, err := a.client.RepoIntentApply(ctx, repoID, planID, choice)
	if err != nil {
		return err
	}
	if result == nil || result.PlanID != planID || result.State != "queued" {
		return errors.New("invalid intent decision response")
	}
	return nil
}
