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
	single       reservationFetcher
	singlePage   map[string]bool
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
	wireRequest  reservationv1.BatchRequest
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
	r := &reservationBatchReader{fetcher: f, single: fetcher, profile: profile, view: view, cached: map[string]reservationv1.Result{}, req: reservationv1.BatchRequest{Schema: reservationv1.BatchSchema, Scope: reservationv1.BatchScope(profile.ServerID, view), Known: map[string]string{}}}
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
		if r.singlePage[repoID] {
			delete(r.singlePage, repoID)
			started := time.Now()
			result, err := fetchReservationProjection(ctx, r.single, repoID)
			if ctx.Err() != nil {
				return reservationv1.Result{}, started, ctx.Err()
			}
			return result, started, err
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
			result, err := reservationv1.ResolveBatchEntry(ctx, r.wireRequest, r.wirePage, entry, r.profile.ServerID, r.profile.ClientID, r.view.RealmID, r.cached, r.paged.FetchPagedBatch)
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
		request, err := r.pageRequest()
		if err != nil {
			r.err = err
			continue
		}
		if r.paged != nil {
			response, err = r.paged.FetchPagedBatch(ctx, request)
			if errors.Is(err, reservationclient.ErrBatchUnsupported) && !r.loaded {
				r.rejectPaged()
				r.paged = nil
				r.req.Schema = reservationv1.BatchSchema
				request.Schema = reservationv1.BatchSchema
				response, err = r.fetcher.FetchBatch(ctx, request)
			}
		} else {
			response, err = r.fetcher.FetchBatch(ctx, request)
		}
		if r.paged == nil && errors.Is(err, reservationclient.ErrBatchItemTooLarge) && ctx.Err() == nil {
			// No bytes from this failed page were accepted. Read at most its
			// four members through the same autolock contract and bounded parser.
			// A failed member stays unknown; it cannot poison the next page.
			page, next, pageErr := reservationv1.BatchPage(reservationv1.BatchInventory(r.view), r.req.After)
			if pageErr == nil {
				r.page = nil
				r.singlePage = map[string]bool{}
				for _, id := range page {
					r.singlePage[id] = true
				}
				r.loaded, r.done, r.req.After = true, next == "", next
				continue
			}
			err = pageErr
		}
		if errors.Is(err, reservationclient.ErrBatchUnsupported) && r.loaded {
			err = errors.New("reservation batch support lost during pagination")
		}
		if err == nil {
			if r.paged == nil {
				r.page, err = reservationv1.ApplyBatch(request, response, r.profile.ServerID, r.profile.ClientID, r.view.RealmID, r.cached)
			} else {
				err = reservationv1.ValidateBatchEnvelope(request, response, r.profile.ServerID, r.profile.ClientID, r.view.RealmID)
				if err == nil {
					r.page = map[string]reservationv1.Result{}
					r.pending = map[string]reservationv1.BatchEntry{}
					r.itemErrors = map[string]error{}
					r.wirePage = response
					r.wireRequest = request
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

// Known is only a bandwidth hint, not an inventory selector. Old workers may
// cap stdin at 4KiB: four page-local UUID/hash pairs fit without losing delta
// reads or changing the server-owned scope, inventory and cursor validation.
// This also bounds a v2 capability probe after its negative cache expires.
func (r *reservationBatchReader) pageRequest() (reservationv1.BatchRequest, error) {
	request := r.req
	page, _, err := reservationv1.BatchPage(reservationv1.BatchInventory(r.view), request.After)
	request.Known = map[string]string{}
	for _, id := range page {
		if version := r.req.Known[id]; version != "" {
			request.Known[id] = version
		}
	}
	return request, err
}
