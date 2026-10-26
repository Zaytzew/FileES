package main

import (
	"context"
	"errors"
	"time"

	"filees/pkg/clientprofile"
	"filees/pkg/clientview"
	reservationv1 "filees/pkg/reservation/v1"
	"filees/pkg/reservationclient"
)

type reservationBatchFetcher interface {
	FetchBatch(context.Context, reservationv1.BatchRequest) (reservationv1.BatchResponse, error)
}

type reservationPagedBatchFetcher interface {
	FetchPagedBatch(context.Context, reservationv1.BatchRequest) (reservationv1.BatchResponse, error)
}

// One refresh owns this cursor and retains only its current page/cache.
// Page failures stop the stream; fragment failures affect only that item.
type reservationBatchReader struct {
	fetcher      reservationBatchFetcher
	profile      clientprofile.Profile
	view         clientview.View
	req          reservationv1.BatchRequest
	cached       map[string]reservationv1.Result
	page         map[string]reservationv1.Result
	started      time.Time
	loaded, done bool
	err          error
	paged        reservationPagedBatchFetcher
	pending      map[string]reservationv1.BatchEntry
	itemErrors   map[string]error
	wirePage     reservationv1.BatchResponse
	rejectPaged  func()
}

func (c *reservationProjectionCoordinator) batchReader(fetcher reservationFetcher, profile clientprofile.Profile, view clientview.View) *reservationBatchReader {
	f, ok := fetcher.(reservationBatchFetcher)
	if !ok {
		return nil
	}
	c.mu.RLock()
	if time.Now().Before(c.batchLegacyUntil[profile.ServerID]) {
		c.mu.RUnlock()
		return nil
	}
	r := &reservationBatchReader{fetcher: f, profile: profile, view: view, cached: map[string]reservationv1.Result{}, req: reservationv1.BatchRequest{Schema: reservationv1.BatchSchema, Scope: reservationv1.BatchScope(profile.ServerID, view), Known: map[string]string{}}}
	for key, cache := range c.results {
		if key.ServerID == profile.ServerID && cache.present && cache.profileEpoch == c.profileEpochs[profile.ServerID] && cache.result.Schema == reservationv1.AutolockSchema && cache.result.RepositoryState == "active" {
			r.cached[key.RepoID] = cache.result
		}
	}
	pagedLegacy := time.Now().Before(c.pagedLegacyUntil[profile.ServerID])
	epoch := c.profileEpochs[profile.ServerID]
	c.mu.RUnlock()
	if paged, ok := fetcher.(reservationPagedBatchFetcher); ok && !pagedLegacy {
		r.paged = paged
		r.req.Schema = reservationv1.BatchPagedSchema
		r.rejectPaged = func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.profileEpochs[profile.ServerID] == epoch {
				c.pagedLegacyUntil[profile.ServerID] = time.Now().Add(5 * time.Minute)
			}
		}
	}
	// Hash potentially large immutable payloads outside the coordinator lock.
	for id, result := range r.cached {
		r.req.Known[id] = reservationv1.BatchVersion(r.req.Scope, result)
	}
	return r
}

func (r *reservationBatchReader) fetch(ctx context.Context, repoID string) (reservationv1.Result, time.Time, error) {
	for {
		if err := ctx.Err(); err != nil {
			return reservationv1.Result{}, time.Time{}, err
		}
		if r.err != nil {
			return reservationv1.Result{}, time.Time{}, r.err
		}
		if err := r.itemErrors[repoID]; err != nil {
			return reservationv1.Result{}, time.Time{}, err
		}
		if result, ok := r.page[repoID]; ok {
			return result, r.started, nil
		}
		if entry, ok := r.pending[repoID]; ok {
			result, err := reservationv1.ResolveBatchEntry(ctx, r.req, r.wirePage, entry, r.profile.ServerID, r.profile.ClientID, r.view.RealmID, r.cached, r.paged.FetchPagedBatch)
			if errors.Is(err, reservationclient.ErrBatchUnsupported) {
				err = errors.New("reservation batch support lost during chunk transfer")
			}
			delete(r.pending, repoID)
			if err != nil {
				r.itemErrors[repoID] = err
				return reservationv1.Result{}, time.Time{}, err
			}
			r.page[repoID] = result
			return result, r.started, nil
		}
		if r.done {
			return reservationv1.Result{}, time.Time{}, errors.New("repository absent from authenticated state inventory")
		}
		if r.paged != nil && r.loaded {
			r.req.After = r.wirePage.Next
		}
		r.started = time.Now()
		var response reservationv1.BatchResponse
		var err error
		if r.paged != nil {
			response, err = r.paged.FetchPagedBatch(ctx, r.req)
			if errors.Is(err, reservationclient.ErrBatchUnsupported) && !r.loaded {
				r.rejectPaged()
				r.paged = nil
				r.req.Schema = reservationv1.BatchSchema
				response, err = r.fetcher.FetchBatch(ctx, r.req)
			}
		} else {
			response, err = r.fetcher.FetchBatch(ctx, r.req)
		}
		if errors.Is(err, reservationclient.ErrBatchUnsupported) && r.loaded {
			err = errors.New("reservation batch support lost during pagination")
		}
		if err == nil {
			if r.paged == nil {
				r.page, err = reservationv1.ApplyBatch(r.req, response, r.profile.ServerID, r.profile.ClientID, r.view.RealmID, r.cached)
			} else {
				err = reservationv1.ValidateBatchEnvelope(r.req, response, r.profile.ServerID, r.profile.ClientID, r.view.RealmID)
				if err == nil {
					r.page = map[string]reservationv1.Result{}
					r.pending = map[string]reservationv1.BatchEntry{}
					r.itemErrors = map[string]error{}
					r.wirePage = response
					for _, entry := range response.Entries {
						r.pending[entry.RepoID] = entry
					}
				}
			}
		}
		if err != nil {
			r.err = err
			continue
		}
		r.loaded, r.done = true, response.Next == ""
		// Keep the originating cursor while fragments of this page are read.
		// Move it only when requesting the next ordinary page.
		if r.paged == nil {
			r.req.After = response.Next
		}
		// Request versions remain the immutable baseline of this pass. Scope
		// and strict cursor validation prevent loops or mixed authority pages.
	}
}
