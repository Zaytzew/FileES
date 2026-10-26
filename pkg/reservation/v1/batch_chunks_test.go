package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"filees/pkg/clientview"
	"filees/pkg/pathownership"
)

func pagedFixture(t *testing.T) (clientview.View, map[string]Result, BatchRequest, BatchResponse) {
	t.Helper()
	view, results := batchFixture(4)
	id := view.Repositories[0].RepoID
	result := results[id]
	for i := 0; i < 18000; i++ {
		result.PathOwnership.Entries = append(result.PathOwnership.Entries, pathownership.Entry{Path: fmt.Sprintf("docs/%05d-%s.txt", i, strings.Repeat("x", 320)), Object: pathownership.Object{ID: fmt.Sprintf("%064x", i), Kind: "file", CreatedRevision: 1}, OwnerRealmID: repoID})
	}
	raw, _ := json.Marshal(result)
	if len(raw) <= 8<<20 {
		t.Fatal("fixture must reproduce the live 8 MiB boundary", len(raw))
	}
	results[id] = result
	req := BatchRequest{Schema: BatchPagedSchema, Scope: BatchScope("lab", view)}
	response := pagedResponse(t, view, results, req)
	return view, results, req, response
}

func pagedResponse(t *testing.T, view clientview.View, source map[string]Result, req BatchRequest) BatchResponse {
	t.Helper()
	ids := BatchInventory(view)
	page, next, err := BatchPage(ids, req.After)
	if err != nil {
		t.Fatal(err)
	}
	if req.Chunk != nil {
		page = []string{req.Chunk.RepoID}
	}
	r := BatchResponse{Schema: BatchPagedSchema, Scope: req.Scope, ServerID: "lab", ClientID: view.ClientID, RealmID: view.RealmID, After: req.After, Next: next, Repositories: ids, Entries: []BatchEntry{}, Chunk: req.Chunk}
	for _, id := range page {
		entry, err := PagedBatchEntry(req.Scope, source[id], req.Known[id], req.Chunk)
		if err != nil {
			t.Fatal(err)
		}
		r.Entries = append(r.Entries, entry)
	}
	raw, _ := json.Marshal(r)
	if len(raw) >= 8<<20 {
		t.Fatal("unbounded wire page", len(raw))
	}
	parsed, err := ParseBatchResponse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestPagedBatchAboveEightMiBAndDelta(t *testing.T) {
	view, source, req, page := pagedFixture(t)
	cache := map[string]Result{}
	calls := 0
	fetch := func(ctx context.Context, next BatchRequest) (BatchResponse, error) {
		calls++
		return pagedResponse(t, view, source, next), ctx.Err()
	}
	for _, entry := range page.Entries {
		r, err := ResolveBatchEntry(t.Context(), req, page, entry, "lab", view.ClientID, view.RealmID, nil, fetch)
		if err != nil {
			t.Fatal(err)
		}
		cache[entry.RepoID] = r
		if !r.AsOf.Equal(entry.AsOf) || r.Generation != entry.Generation {
			t.Fatal("chunk renewed observation")
		}
	}
	if calls < 8 || len(cache) != 4 || len(cache[view.Repositories[0].RepoID].PathOwnership.Entries) != 18000 {
		t.Fatal("incomplete snapshot", calls)
	}
	// A lock-only change at the same SVN revision invalidates the entire hash.
	original := source[view.Repositories[0].RepoID]
	changed := original
	changed.Reservations = []Reservation{{Path: "new.txt", Token: "new-lock", OwnerRealmID: repoID}}
	if BatchVersion(req.Scope, original) == BatchVersion(req.Scope, changed) {
		t.Fatal("lock change ignored")
	}
	req.Known = map[string]string{}
	for id, r := range cache {
		req.Known[id] = BatchVersion(req.Scope, r)
	}
	delta := pagedResponse(t, view, source, req)
	for _, entry := range delta.Entries {
		if entry.Result != nil || entry.Chunk != nil {
			t.Fatal("unchanged large snapshot resent")
		}
		if _, err := ResolveBatchEntry(t.Context(), req, delta, entry, "lab", view.ClientID, view.RealmID, cache, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPagedBatchRejectsMixedOrIncompleteChunks(t *testing.T) {
	view, source, req, page := pagedFixture(t)
	entry := page.Entries[0]
	for _, mode := range []string{"network", "cancel", "offset", "total", "hash", "scope", "actor", "inventory", "version", "observed-fields"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			fetch := func(ctx context.Context, next BatchRequest) (BatchResponse, error) {
				calls++
				if mode == "network" {
					return BatchResponse{}, errors.New("connection lost")
				}
				if mode == "cancel" {
					return BatchResponse{}, context.Canceled
				}
				r := pagedResponse(t, view, source, next)
				e := &r.Entries[0]
				switch mode {
				case "offset":
					e.Chunk.Offset = 0
				case "total":
					e.Chunk.Total++
				case "hash":
					e.Chunk.Data[0] ^= 1
				case "scope":
					r.Scope = strings.Repeat("0", 64)
				case "actor":
					r.ClientID = "00000000-0000-4000-8000-000000000099"
				case "inventory":
					r.Repositories = r.Repositories[:len(r.Repositories)-1]
				case "version":
					e.Version = strings.Repeat("0", 64)
				case "observed-fields":
					e.Chunk.Total = BatchMaxItemBytes + 1
				}
				return r, nil
			}
			r, err := ResolveBatchEntry(t.Context(), req, page, entry, "lab", view.ClientID, view.RealmID, nil, fetch)
			if err == nil || r.RepoID != "" || calls == 0 {
				t.Fatal("partial/mixed result escaped", mode, err)
			}
		})
	}
	// Never accept a first fragment as a full v1 page or allocate over the cap.
	if _, err := ApplyBatch(req, page, "lab", view.ClientID, view.RealmID, nil); err == nil {
		t.Fatal("partial page accepted")
	}
	bad := page
	bad.Entries = append([]BatchEntry(nil), page.Entries...)
	copyChunk := *entry.Chunk
	copyChunk.Total = BatchMaxItemBytes + 1
	bad.Entries[0].Chunk = &copyChunk
	if _, err := ResolveBatchEntry(t.Context(), req, bad, bad.Entries[0], "lab", view.ClientID, view.RealmID, nil, nil); err == nil {
		t.Fatal("unbounded assembly accepted")
	}
	// Each new request requires the original content version, even when HEAD
	// remains unchanged. An arbitrary cursor cannot restart at a different byte.
	changed := source[entry.RepoID]
	changed.Detail = "changed"
	if _, err := PagedBatchEntry(req.Scope, changed, "", &BatchChunkRequest{RepoID: entry.RepoID, Version: entry.Version, Offset: BatchChunkBytes}); err == nil {
		t.Fatal("content version drift accepted")
	}
}

func TestPagedBatchUnavailableDoesNotConferOwnership(t *testing.T) {
	view, source := batchFixture(2)
	req := BatchRequest{Schema: BatchPagedSchema, Scope: BatchScope("lab", view)}
	page := pagedResponse(t, view, source, req)
	page.Entries[0].Result = nil
	page.Entries[0].Unavailable = "item_too_large"
	if _, err := ResolveBatchEntry(t.Context(), req, page, page.Entries[0], "lab", view.ClientID, view.RealmID, nil, nil); err == nil {
		t.Fatal("unavailable became zero locks")
	}
	if _, err := ResolveBatchEntry(t.Context(), req, page, page.Entries[1], "lab", view.ClientID, view.RealmID, nil, nil); err != nil {
		t.Fatal("healthy sibling lost", err)
	}
	req.Schema = BatchSchema
	req.Chunk = &BatchChunkRequest{RepoID: repoID, Version: strings.Repeat("a", 64), Offset: BatchChunkBytes}
	if req.Validate() == nil {
		t.Fatal("legacy chunk request accepted")
	}
}
