package v1

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// V2 retains the four-repository inventory and delta hashes of v1. A large
// immutable result travels in bounded chunks; no partial ownership is usable.
const BatchPagedSchema = "filees.reservation-batch/v2"
const BatchChunkBytes = 1 << 20
const BatchMaxItemBytes = 128 << 20

type BatchChunkRequest struct {
	RepoID  string `json:"repo_id"`
	Version string `json:"version"`
	Offset  int    `json:"offset"`
}

type BatchChunk struct {
	Offset int    `json:"offset"`
	Total  int    `json:"total"`
	Data   []byte `json:"data"`
}

func (r BatchChunkRequest) valid() bool {
	return batchID(r.RepoID) && batchHash(r.Version) && r.Offset > 0 && r.Offset < BatchMaxItemBytes && r.Offset%BatchChunkBytes == 0
}

func batchContent(r Result) Result {
	r.AsOf, r.Generation, r.ViewGeneratedAt, r.StorageWrite = time.Time{}, "", nil, nil
	return r
}

func validateBatchEntry(schema string, e BatchEntry) error {
	fail := errors.New("invalid reservation chunk entry")
	if e.Chunk == nil && e.Unavailable == "" {
		return nil
	}
	if schema != BatchPagedSchema || e.Result != nil {
		return fail
	}
	if e.Unavailable != "" {
		if e.Unavailable != "item_too_large" || e.Chunk != nil {
			return fail
		}
		return nil
	}
	c := e.Chunk
	if c.Total < 1 || c.Total > BatchMaxItemBytes || c.Offset < 0 || c.Offset >= c.Total || c.Offset%BatchChunkBytes != 0 || len(c.Data) != min(BatchChunkBytes, c.Total-c.Offset) || e.AsOf.IsZero() || e.Generation == "" {
		return fail
	}
	return nil
}

// PagedBatchEntry never raises the v1 limit. Unchanged large content is still
// a small delta. A continuation is bound to this content version and offset.
func PagedBatchEntry(scope string, r Result, known string, continuation *BatchChunkRequest) (BatchEntry, error) {
	e := NewBatchEntry(scope, r, known)
	if continuation != nil && (continuation.RepoID != r.RepoID || continuation.Version != e.Version || !continuation.valid()) {
		return BatchEntry{}, errors.New("reservation chunk content changed")
	}
	raw, err := json.Marshal(batchContent(r))
	if err != nil {
		return BatchEntry{}, err
	}
	if len(raw) > BatchMaxItemBytes {
		if continuation != nil {
			return BatchEntry{}, errors.New("reservation chunk item exceeds limit")
		}
		e.Result = nil
		e.Unavailable = "item_too_large"
		return e, nil
	}
	// Validate the complete source even when returning only a delta or fragment.
	full, err := json.Marshal(r)
	if err != nil {
		return BatchEntry{}, err
	}
	if _, err = ParseResult(full); err != nil {
		return BatchEntry{}, err
	}
	if continuation == nil && e.Result == nil {
		return e, nil
	}
	if continuation == nil && len(full) <= BatchChunkBytes {
		return e, nil
	}
	offset := 0
	if continuation != nil {
		offset = continuation.Offset
	}
	if offset >= len(raw) {
		return BatchEntry{}, errors.New("reservation chunk offset outside content")
	}
	e.Result = nil
	// Do not retain the full serialized snapshot behind a small slice.
	e.Chunk = &BatchChunk{Offset: offset, Total: len(raw), Data: append([]byte(nil), raw[offset:min(offset+BatchChunkBytes, len(raw))]...)}
	return e, nil
}

// ValidateBatchEnvelope checks the whole authenticated selector/inventory
// before any item is assembled. Continuations cannot select another page.
func ValidateBatchEnvelope(req BatchRequest, r BatchResponse, serverID, clientID, realmID string) error {
	fail := errors.New("reservation batch does not match request or authority")
	if req.Validate() != nil || r.validateShape() != nil || req.Schema != r.Schema || r.Scope != req.Scope || r.After != req.After || r.ServerID != serverID || r.ClientID != clientID || r.RealmID != realmID {
		return fail
	}
	if (req.Chunk == nil) != (r.Chunk == nil) {
		return fail
	}
	if req.Chunk != nil {
		if *req.Chunk != *r.Chunk {
			return fail
		}
		e := r.Entries[0]
		if e.Version != req.Chunk.Version || e.Chunk == nil || e.Chunk.Offset != req.Chunk.Offset {
			return fail
		}
	} else {
		for _, e := range r.Entries {
			if e.Chunk != nil && e.Chunk.Offset != 0 {
				return fail
			}
		}
	}
	return nil
}

type BatchChunkFetcher func(context.Context, BatchRequest) (BatchResponse, error)

// ResolveBatchEntry exposes a result only after all bytes, strict decoding,
// the content hash and the original authority have been checked. First-page
// observations survive assembly unchanged; subsequent chunks never renew TTL.
func ResolveBatchEntry(ctx context.Context, req BatchRequest, page BatchResponse, e BatchEntry, serverID, clientID, realmID string, cached map[string]Result, fetch BatchChunkFetcher) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	fail := errors.New("invalid reservation assembled content")
	if err := ValidateBatchEnvelope(req, page, serverID, clientID, realmID); err != nil {
		return Result{}, err
	}
	found := false
	for _, entry := range page.Entries {
		if entry.RepoID == e.RepoID {
			e = entry
			found = true
			break
		}
	}
	if !found || validateBatchEntry(req.Schema, e) != nil {
		return Result{}, fail
	}
	if e.Unavailable != "" {
		return Result{}, errors.New("reservation item exceeds bounded assembly limit")
	}
	if e.Chunk != nil {
		if e.Chunk.Offset != 0 || fetch == nil {
			return Result{}, fail
		}
		raw := make([]byte, e.Chunk.Total)
		offset := copy(raw, e.Chunk.Data)
		for offset < len(raw) {
			if err := ctx.Err(); err != nil {
				return Result{}, err
			}
			nextReq := req
			nextReq.Chunk = &BatchChunkRequest{RepoID: e.RepoID, Version: e.Version, Offset: offset}
			next, err := fetch(ctx, nextReq)
			if err != nil {
				return Result{}, err
			}
			if err = ValidateBatchEnvelope(nextReq, next, serverID, clientID, realmID); err != nil {
				return Result{}, err
			}
			if !slices.Equal(next.Repositories, page.Repositories) || next.Next != page.Next {
				return Result{}, fail
			}
			chunk := next.Entries[0].Chunk
			if chunk.Total != len(raw) {
				return Result{}, fail
			}
			offset += copy(raw[offset:], chunk.Data)
		}
		var result Result
		if err := decodeExactlyOne(raw, &result); err != nil {
			return Result{}, err
		}
		// These fields belong only to the first authenticated observation.
		if !result.AsOf.IsZero() || result.Generation != "" || result.ViewGeneratedAt != nil || result.StorageWrite != nil {
			return Result{}, fail
		}
		e.Result = &result
		e.Chunk = nil
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	result := Result{}
	if e.Result != nil {
		result = *e.Result
	} else {
		var ok bool
		result, ok = cached[e.RepoID]
		if !ok || req.Known[e.RepoID] != e.Version {
			return Result{}, fail
		}
	}
	if result.RepoID != e.RepoID || result.Schema != AutolockSchema || result.RepositoryState != "active" || BatchVersion(req.Scope, result) != e.Version {
		return Result{}, fail
	}
	result.AsOf, result.Generation, result.ViewGeneratedAt, result.StorageWrite = e.AsOf, e.Generation, e.ViewGeneratedAt, e.StorageWrite
	raw, err := json.Marshal(result)
	if err != nil {
		return Result{}, err
	}
	return ParseResult(raw)
}
