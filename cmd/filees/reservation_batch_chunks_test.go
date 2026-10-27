package main

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"filees/pkg/clientprofile"
	"filees/pkg/config"
	"filees/pkg/reposupervisor"
	reservation "filees/pkg/reservation/v1"
	"filees/pkg/reservationclient"
)

type pagedTestFetcher struct {
	*batchTestFetcher
	calls, chunks int
	reject        bool
	failChunk     error
	onChunk       func()
}

func (f *pagedTestFetcher) FetchPagedBatch(ctx context.Context, req reservation.BatchRequest) (reservation.BatchResponse, error) {
	f.calls++
	if f.legacyLimit {
		raw, _ := json.Marshal(req)
		if len(raw)+1 > 4096 {
			return reservation.BatchResponse{}, errors.New("request exceeds size limit before schema negotiation")
		}
	}
	if f.reject {
		return reservation.BatchResponse{}, reservationclient.ErrBatchUnsupported
	}
	if req.Chunk != nil {
		f.chunks++
		if f.onChunk != nil {
			f.onChunk()
		}
		if f.failChunk != nil {
			return reservation.BatchResponse{}, f.failChunk
		}
	}
	ids := reservation.BatchInventory(f.view)
	page, next, err := reservation.BatchPage(ids, req.After)
	if err != nil {
		return reservation.BatchResponse{}, err
	}
	if req.Chunk != nil {
		page = []string{req.Chunk.RepoID}
	}
	r := reservation.BatchResponse{Schema: reservation.BatchPagedSchema, Scope: req.Scope, ServerID: "lab", ClientID: f.view.ClientID, RealmID: f.view.RealmID, After: req.After, Next: next, Repositories: ids, Entries: []reservation.BatchEntry{}, Chunk: req.Chunk}
	for _, id := range page {
		source := f.result(id)
		if id == ids[0] {
			source.Detail = strings.Repeat("x", reservation.BatchChunkBytes+200) + strconv.Itoa(f.changed)
		}
		e, err := reservation.PagedBatchEntry(req.Scope, source, req.Known[id], req.Chunk)
		if err != nil {
			return reservation.BatchResponse{}, err
		}
		r.Entries = append(r.Entries, e)
	}
	return r, ctx.Err()
}

func TestReservationPagedReprobeFitsLegacyLimitAfterCapabilityExpiry(t *testing.T) {
	c, old := batchCoordinatorFixture(t, 55)
	old.legacyLimit = true
	f := &pagedTestFetcher{batchTestFetcher: old, reject: true}
	c.newClient = func(clientprofile.Profile) (reservationFetcher, error) { return f, nil }
	c.refresh(t.Context(), "lab")
	c.refresh(t.Context(), "lab")
	c.pagedLegacyUntil["lab"] = time.Now().Add(-time.Second)
	c.refresh(t.Context(), "lab")
	if f.calls != 2 || f.batchCalls != 42 || f.legacyCalls != 0 || f.changed != 55 {
		t.Fatal("reprobe lost delta or bypassed batch", f.calls, f.batchCalls, f.legacyCalls, f.changed)
	}
	for _, r := range c.results {
		if !r.present || r.offline {
			t.Fatal("capability expiry revived request-size outage")
		}
	}
}

func TestReservationPagedCoordinatorPaginationDeltaAndFailureIsolation(t *testing.T) {
	c, old := batchCoordinatorFixture(t, 9)
	f := &pagedTestFetcher{batchTestFetcher: old}
	c.newClient = func(clientprofile.Profile) (reservationFetcher, error) { return f, nil }
	before := time.Now()
	c.refresh(t.Context(), "lab")
	if len(c.results) != 9 || f.calls != 4 || f.chunks != 1 || f.batchCalls != 0 || f.legacyCalls != 0 {
		t.Fatal("wrong initialization", len(c.results), f.calls, f.chunks, f.batchCalls)
	}
	key := reposupervisor.Key{ServerID: "lab", RepoID: f.view.Repositories[0].RepoID}
	previous := c.results[key]
	if previous.receivedAt.Before(before) || previous.receivedAt.After(time.Now()) {
		t.Fatal("bad first observation")
	}
	c.refresh(t.Context(), "lab")
	if f.calls != 7 || f.chunks != 1 {
		t.Fatal("unchanged large snapshot resent", f.calls, f.chunks)
	}
	// Force a new large payload and lose its continuation. Eight siblings
	// retain successful observations, the failed item never becomes fresh/zero.
	previous = c.results[key]
	f.changed++
	f.failChunk = errors.New("lost fragment")
	c.refresh(t.Context(), "lab")
	fresh := 0
	for k, r := range c.results {
		if k != key && r.present && !r.offline {
			fresh++
		}
	}
	if fresh != 8 || !c.results[key].present || !c.results[key].offline || !c.results[key].receivedAt.Equal(previous.receivedAt) {
		t.Fatal("fragment failure poisoned siblings", fresh, c.results[key])
	}
	if reason := ownershipCacheReason(config.Repo{ID: key.RepoID, RealmID: f.view.RealmID}, c.results[key], f.view, true, false, 0, time.Now()); reason != "state_lane_offline" {
		t.Fatal("failed fragment granted ownership", reason)
	}
	if f.legacyCalls != 0 {
		t.Fatal("failure weakened protocol")
	}
}

func TestReservationPagedCoordinatorNegotiatesOldServerOnlyBeforeData(t *testing.T) {
	c, old := batchCoordinatorFixture(t, 5)
	f := &pagedTestFetcher{batchTestFetcher: old, reject: true}
	c.newClient = func(clientprofile.Profile) (reservationFetcher, error) { return f, nil }
	c.refresh(t.Context(), "lab")
	if len(c.results) != 5 || f.calls != 1 || f.batchCalls != 2 || f.legacyCalls != 0 {
		t.Fatal("old batch negotiation failed", len(c.results), f.calls, f.batchCalls)
	}
	c.refresh(t.Context(), "lab")
	if f.calls != 1 || f.batchCalls != 4 {
		t.Fatal("unsupported paged schema probed during backoff", f.calls, f.batchCalls)
	}
	c2, old2 := batchCoordinatorFixture(t, 4)
	f2 := &pagedTestFetcher{batchTestFetcher: old2, failChunk: reservationclient.ErrBatchUnsupported}
	c2.newClient = func(clientprofile.Profile) (reservationFetcher, error) { return f2, nil }
	c2.refresh(t.Context(), "lab")
	if f2.batchCalls != 0 || f2.legacyCalls != 0 {
		t.Fatal("mid-transfer downgrade")
	}
	fresh := 0
	for _, r := range c2.results {
		if r.present && !r.offline {
			fresh++
		}
	}
	if fresh != 3 {
		t.Fatal("healthy siblings discarded", fresh)
	}
}

func TestReservationPagedReaderKeepsOriginalReceipt(t *testing.T) {
	c, old := batchCoordinatorFixture(t, 4)
	f := &pagedTestFetcher{batchTestFetcher: old}
	reader := c.batchReader(f, c.profiles["lab"], f.view)
	// Read a small sibling first, then model time spent assembling the large one.
	_, start, err := reader.fetch(t.Context(), f.view.Repositories[1].RepoID)
	if err != nil {
		t.Fatal(err)
	}
	reader.started = reader.started.Add(-time.Minute)
	_, assembled, err := reader.fetch(t.Context(), f.view.Repositories[0].RepoID)
	if err != nil || !assembled.Equal(start.Add(-time.Minute)) {
		t.Fatal("fragment renewed TTL", err)
	}
}

func TestReservationPagedCoordinatorRejectsPreviousProfileDuringAssembly(t *testing.T) {
	c, old := batchCoordinatorFixture(t, 4)
	f := &pagedTestFetcher{batchTestFetcher: old}
	f.onChunk = func() { c.mu.Lock(); c.profileEpochs["lab"]++; c.mu.Unlock(); f.onChunk = nil }
	c.newClient = func(clientprofile.Profile) (reservationFetcher, error) { return f, nil }
	c.refresh(t.Context(), "lab")
	if len(c.results) != 0 {
		t.Fatal("previous profile's assembled authority escaped")
	}
}
