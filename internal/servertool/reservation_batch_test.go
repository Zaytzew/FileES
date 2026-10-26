package servertool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filees/pkg/clientview"
	"filees/pkg/pathownership"
	reservationv1 "filees/pkg/reservation/v1"
	"filees/pkg/serverconfig"
	"github.com/google/uuid"
)

func TestReservationBatchAuthorityPaginationLiveReadAndFailures(t *testing.T) {
	c := serverconfig.Config{ServerID: "lab"}
	c.Activation.Root = t.TempDir()
	c.Activation.ServiceWorkingCopy = t.TempDir()
	v := clientview.View{Schema: clientview.Schema, ServerDisplayName: "Lab", ClientID: uuid.NewString(), RealmID: uuid.NewString(), Generation: 1, GeneratedAt: time.Now().UTC(), ClientRole: "normal"}
	for i := 0; i < 9; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		v.Repositories = append(v.Repositories, clientview.Repository{RepoID: id, State: "active", Access: "rw", DisplayName: id, URL: "svn+ssh://_filees-data@host/" + id, OwnerRealmID: v.RealmID})
	}
	viewPath := filepath.Join(c.Activation.ServiceWorkingCopy, "clients", v.ClientID, "view.json")
	if _, err := clientview.StoreIfNewer(viewPath, v); err != nil {
		t.Fatal(err)
	}
	req := reservationv1.BatchRequest{Schema: reservationv1.BatchSchema, Scope: reservationv1.BatchScope(c.ServerID, v), Known: map[string]string{}}
	reads := 0
	read := func(ctx context.Context, id string) (reservationv1.Result, error) {
		reads++
		return reservationv1.Result{Schema: reservationv1.AutolockSchema, RepoID: id, RepositoryState: "active", AsOf: time.Now(), Generation: "1", ViewGeneration: v.Generation, ViewGeneratedAt: &v.GeneratedAt, PathOwnership: &pathownership.Snapshot{RepositoryUUID: id, Revision: 1}}, ctx.Err()
	}
	cache := map[string]reservationv1.Result{}
	for pass := 0; pass < 2; pass++ {
		req.After = ""
		pages := 0
		for {
			raw, err := reservationBatchWith(t.Context(), c, v.ClientID, req, read)
			if err != nil {
				t.Fatal(err)
			}
			response, err := reservationv1.ParseBatchResponse(raw)
			if err != nil {
				t.Fatal(err)
			}
			merged, err := reservationv1.ApplyBatch(req, response, c.ServerID, v.ClientID, v.RealmID, cache)
			if err != nil {
				t.Fatal(err)
			}
			if pass == 1 {
				for _, e := range response.Entries {
					if e.Result != nil {
						t.Fatal("unchanged content resent")
					}
				}
			}
			for id, result := range merged {
				cache[id] = result
				req.Known[id] = reservationv1.BatchVersion(req.Scope, result)
			}
			pages++
			if response.Next == "" {
				break
			}
			req.After = response.Next
		}
		if pages != 3 || reads != 9*(pass+1) {
			t.Fatal("source skipped or pages repeated", pages, reads)
		}
	}
	req.After = ""
	failedReads := 0
	raw, err := reservationBatchWith(t.Context(), c, v.ClientID, req, func(ctx context.Context, id string) (reservationv1.Result, error) {
		failedReads++
		if failedReads == 2 {
			return reservationv1.Result{}, errors.New("read failed")
		}
		return read(ctx, id)
	})
	if err == nil || len(raw) != 0 {
		t.Fatal("partial success escaped")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reservationBatchWith(ctx, c, v.ClientID, req, read); err == nil {
		t.Fatal("cancel accepted")
	}
	if _, err := reservationBatchWith(t.Context(), c, uuid.NewString(), req, read); err == nil {
		t.Fatal("unknown actor accepted")
	}
	// Access changes invalidate the cursor even if the selected page IDs survive.
	v.Generation++
	v.Repositories[0].Access = "r"
	v.GeneratedAt = time.Now().UTC()
	if _, err := clientview.StoreIfNewer(viewPath, v); err != nil {
		t.Fatal(err)
	}
	before := reads
	if _, err := reservationBatchWith(t.Context(), c, v.ClientID, req, read); err == nil || reads != before {
		t.Fatal("old scope read authority")
	}
}

func TestReservationPagedBatchLargeItemPreservesAuthorityAndSiblings(t *testing.T) {
	c := serverconfig.Config{ServerID: "lab"}
	c.Activation.Root, c.Activation.ServiceWorkingCopy = t.TempDir(), t.TempDir()
	v := clientview.View{Schema: clientview.Schema, ServerDisplayName: "Lab", ClientID: uuid.NewString(), RealmID: uuid.NewString(), Generation: 1, GeneratedAt: time.Now().UTC(), ClientRole: "normal"}
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		v.Repositories = append(v.Repositories, clientview.Repository{RepoID: id, State: "active", Access: "rw", DisplayName: id, URL: "svn+ssh://_filees-data@host/" + id, OwnerRealmID: v.RealmID})
	}
	viewPath := filepath.Join(c.Activation.ServiceWorkingCopy, "clients", v.ClientID, "view.json")
	if _, err := clientview.StoreIfNewer(viewPath, v); err != nil {
		t.Fatal(err)
	}
	large := reservationv1.Result{Schema: reservationv1.AutolockSchema, RepoID: v.Repositories[0].RepoID, RepositoryState: "active", AsOf: time.Now(), Generation: "1", PathOwnership: &pathownership.Snapshot{RepositoryUUID: v.Repositories[0].RepoID, Revision: 1}}
	for i := 0; i < 18000; i++ {
		large.PathOwnership.Entries = append(large.PathOwnership.Entries, pathownership.Entry{Path: fmt.Sprintf("docs/%05d-%s", i, strings.Repeat("x", 320)), Object: pathownership.Object{ID: fmt.Sprintf("%064x", i), Kind: "file", CreatedRevision: 1}, OwnerRealmID: v.RealmID})
	}
	raw, _ := json.Marshal(large)
	if len(raw) <= 8<<20 {
		t.Fatal("fixture below regression boundary")
	}
	read := func(ctx context.Context, id string) (reservationv1.Result, error) {
		if id == large.RepoID {
			return large, ctx.Err()
		}
		r := large
		r.RepoID = id
		r.PathOwnership = &pathownership.Snapshot{RepositoryUUID: id, Revision: 1}
		return r, ctx.Err()
	}
	req := reservationv1.BatchRequest{Schema: reservationv1.BatchSchema, Scope: reservationv1.BatchScope(c.ServerID, v)}
	if raw, err := reservationBatchWith(t.Context(), c, v.ClientID, req, read); err == nil || len(raw) != 0 || !strings.Contains(err.Error(), "item exceeds limit") {
		t.Fatal("v1 did not reproduce failure", err)
	}
	req.Schema = reservationv1.BatchPagedSchema
	fetch := func(ctx context.Context, next reservationv1.BatchRequest) (reservationv1.BatchResponse, error) {
		raw, err := reservationBatchWith(ctx, c, v.ClientID, next, read)
		if err != nil {
			return reservationv1.BatchResponse{}, err
		}
		if len(raw) > 8<<20 {
			t.Fatal("unbounded response", len(raw))
		}
		return reservationv1.ParseBatchResponse(raw)
	}
	page, err := fetch(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	assembled, err := reservationv1.ResolveBatchEntry(t.Context(), req, page, page.Entries[0], c.ServerID, v.ClientID, v.RealmID, nil, fetch)
	if err != nil || len(assembled.PathOwnership.Entries) != 18000 {
		t.Fatal("large item not recovered", err)
	}
	// Mid-transfer version change must invalidate only the unfinished result.
	large.Reservations = []reservationv1.Reservation{{Path: "new.txt", Token: "changed", OwnerRealmID: v.RealmID}}
	if _, err := reservationv1.ResolveBatchEntry(t.Context(), req, page, page.Entries[0], c.ServerID, v.ClientID, v.RealmID, nil, fetch); err == nil {
		t.Fatal("mixed live versions accepted")
	}
	if _, err := reservationv1.ResolveBatchEntry(t.Context(), req, page, page.Entries[1], c.ServerID, v.ClientID, v.RealmID, nil, fetch); err != nil {
		t.Fatal("healthy sibling poisoned", err)
	}
	// The same chunk cursor after an ACL/view change has no readable result.
	continuation := req
	continuation.Chunk = &reservationv1.BatchChunkRequest{RepoID: page.Entries[0].RepoID, Version: page.Entries[0].Version, Offset: reservationv1.BatchChunkBytes}
	v.Generation++
	v.Repositories[0].Access = "r"
	if _, err := clientview.StoreIfNewer(viewPath, v); err != nil {
		t.Fatal(err)
	}
	if raw, err := reservationBatchWith(t.Context(), c, v.ClientID, continuation, read); err == nil || len(raw) != 0 {
		t.Fatal("chunk crossed changed authority")
	}
}
