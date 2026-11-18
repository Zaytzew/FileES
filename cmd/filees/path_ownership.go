package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"filees/pkg/client"
	"filees/pkg/clientview"
	"filees/pkg/config"
	"filees/pkg/errcat"
	"filees/pkg/passport"
	"filees/pkg/reposupervisor"
	reservationv1 "filees/pkg/reservation/v1"
)

// Ownership reads only the existing broker lane's latest observation. It never
// opens another broker connection or revives an on-disk stale projection.
func (c *reservationProjectionCoordinator) Ownership(ctx context.Context, repo config.Repo, svn client.Client) (passport.OwnershipView, error) {
	return c.ownership(ctx, repo, svn, true)
}

// HeartbeatOwnership observes locks, not write authority. Locks can change
// without a commit, so HEAD adds no evidence here. Keep every freshness,
// activation, view and local incarnation gate; mutation checks remain live.
func (c *reservationProjectionCoordinator) HeartbeatOwnership(ctx context.Context, repo config.Repo, svn client.Client) (passport.OwnershipView, error) {
	return c.ownership(ctx, repo, svn, false)
}

var errOwnershipObservationChanged = errors.New("ownership after_svn_check: observation_changed")

func (c *reservationProjectionCoordinator) ownership(ctx context.Context, repo config.Repo, svn client.Client, checkHead bool) (passport.OwnershipView, error) {
	if c == nil {
		return passport.OwnershipView{}, errcat.New(errcat.KeyPathOwnerUnavailable, nil, errors.New("ownership coordinator_unavailable"))
	}
	c.mu.RLock()
	epoch := c.profileEpochs[repo.ServerID]
	c.mu.RUnlock()
	view, err := c.ownershipAtEpoch(ctx, repo, svn, checkHead, epoch)
	if err == errOwnershipObservationChanged {
		// At most one retry, entirely bound to the replacement observation.
		// Neither SVN check can be reused or carried into another activation.
		view, err = c.ownershipAtEpoch(ctx, repo, svn, checkHead, epoch)
		if err == errOwnershipObservationChanged {
			return passport.OwnershipView{}, errcat.New(errcat.KeyPathOwnerUnavailable, nil, err)
		}
	}
	return view, err
}

func (c *reservationProjectionCoordinator) ownershipAtEpoch(ctx context.Context, repo config.Repo, svn client.Client, checkHead bool, epoch uint64) (passport.OwnershipView, error) {
	unknown := func(reason string, cause error) (passport.OwnershipView, error) {
		if cause != nil {
			cause = fmt.Errorf("ownership %s: %w", reason, cause)
		} else {
			cause = fmt.Errorf("ownership %s", reason)
		}
		return passport.OwnershipView{}, errcat.New(errcat.KeyPathOwnerUnavailable, nil, cause)
	}
	if err := ctx.Err(); err != nil {
		return unknown("canceled", err)
	}
	key := reposupervisor.Key{ServerID: repo.ServerID, RepoID: repo.ID}
	c.mu.RLock()
	cache := c.results[key]
	view, hasView := c.views[repo.ServerID]
	paused := c.paused[repo.ServerID]
	currentEpoch := c.profileEpochs[repo.ServerID]
	c.mu.RUnlock()
	if currentEpoch != epoch {
		return unknown("activation_changed", nil)
	}
	r := cache.result
	if reason := ownershipCacheReason(repo, cache, view, hasView, paused, epoch, time.Now()); reason != "" {
		c.Poll(repo.ServerID)
		var cause error
		if reason == "state_lane_offline" {
			cause = cache.offlineCause
		}
		if r.OwnershipDetail != "" {
			reason += "; server_detail=" + r.OwnershipDetail
		}
		return unknown(reason, cause)
	}
	// Matching pathnames are not proof across a new revision/replacement.
	if checkHead {
		head, err := svn.Revision(ctx, repo.RepoURL)
		if err != nil {
			c.Poll(repo.ServerID)
			return unknown("head_read_failed", err)
		}
		if head != r.PathOwnership.Revision {
			c.Schedule(repo.ServerID)
			return unknown(fmt.Sprintf("revision_mismatch observed=%d head=%d", r.PathOwnership.Revision, head), nil)
		}
	}
	if err := ctx.Err(); err != nil {
		return unknown("canceled", err)
	}
	info, err := svn.GetInfo(ctx, repo.LocalPath)
	if err != nil {
		return unknown("working_copy_info_failed", err)
	}
	if err := ctx.Err(); err != nil {
		return unknown("canceled", err)
	}
	if !infoHasUUID(info, r.PathOwnership.RepositoryUUID) {
		return unknown("working_copy_incarnation_mismatch", nil)
	}
	// SVN checks may block across a reactivation or a new view. Recheck the
	// binding before returning an observation to the permission reconciler.
	c.mu.RLock()
	current := c.results[key]
	currentView, hasCurrentView := c.views[repo.ServerID]
	reason := ownershipCacheReason(repo, current, currentView, hasCurrentView, c.paused[repo.ServerID], c.profileEpochs[repo.ServerID], time.Now())
	if c.profileEpochs[repo.ServerID] != epoch {
		reason = "activation_changed"
	} else if reason == "" && currentView.Generation > r.ViewGeneration {
		reason = "view_changed"
	} else if reason == "" && !current.receivedAt.Equal(cache.receivedAt) {
		c.mu.RUnlock()
		return passport.OwnershipView{}, errOwnershipObservationChanged
	}
	c.mu.RUnlock()
	if reason != "" {
		var cause error
		if reason == "state_lane_offline" {
			cause = current.offlineCause
		}
		return unknown("after_svn_check: "+reason, cause)
	}
	result := passport.OwnershipView{Owners: map[string]string{}, Holds: map[string]passport.OwnershipHold{}, ObservedAt: cache.receivedAt}
	for _, e := range r.PathOwnership.Entries {
		if e.Kind == "file" {
			result.Owners[e.Path] = e.OwnerRealmID
		}
	}
	for _, hold := range r.Reservations {
		result.Holds[hold.Path] = passport.OwnershipHold{Token: hold.Token, RealmID: hold.OwnerRealmID, Owner: hold.OwnerID, Comment: hold.Comment}
	}
	return result, nil
}

// Return a stable diagnostic discriminator without paths, tokens or credentials.
// The same gates run again after blocking SVN reads; diagnostics never authorize.
func ownershipCacheReason(repo config.Repo, cache cachedReservationResult, view clientview.View, hasView, paused bool, epoch uint64, now time.Time) string {
	r := cache.result
	switch {
	case !hasView:
		return "view_missing"
	case view.RealmID != repo.RealmID:
		return "realm_mismatch"
	case paused:
		return "state_lane_paused"
	case cache.profileEpoch != epoch:
		return "activation_mismatch"
	case !cache.present:
		return "observation_missing"
	case cache.invalidated:
		return "observation_invalidated"
	case cache.offline:
		return "state_lane_offline"
	case cache.detached:
		return "client_detached"
	case cache.receivedAt.IsZero():
		return "receipt_missing"
	case now.Before(cache.receivedAt):
		return "receipt_in_future"
	case now.Sub(cache.receivedAt) > time.Minute:
		return fmt.Sprintf("observation_expired age_ms=%d limit_ms=60000", now.Sub(cache.receivedAt).Milliseconds())
	case r.Schema != reservationv1.AutolockSchema:
		return "ownership_schema_unavailable"
	case r.RepoID != repo.ID:
		return "repository_mismatch"
	case r.RepositoryState != "active":
		return "repository_not_active"
	case r.Unknown:
		return "server_state_unknown"
	case r.Stale:
		return "server_state_stale"
	case r.PathOwnership == nil:
		return "ownership_snapshot_missing"
	case r.ViewGeneration < view.Generation:
		return fmt.Sprintf("view_generation_behind observed=%d required=%d", r.ViewGeneration, view.Generation)
	default:
		return ""
	}
}
