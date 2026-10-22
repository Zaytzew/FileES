//go:build linux || openbsd

package servertool

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filees/internal/storagewatch"
	"filees/pkg/clientview"
	"filees/pkg/pathownership"
	reservationv1 "filees/pkg/reservation/v1"
	"filees/pkg/serverconfig"
	"github.com/google/uuid"
)

func TestReservationBatchRetriesWholePageAndReauthorizes(t *testing.T) {
	for _, mode := range []string{"one-change", "authority-changed", "permanent-change", "other-error", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			c := serverconfig.Config{ServerID: "lab"}
			c.Activation.Root, c.Activation.ServiceWorkingCopy = t.TempDir(), t.TempDir()
			v := clientview.View{Schema: clientview.Schema, ServerDisplayName: "Lab", ClientID: uuid.NewString(), RealmID: uuid.NewString(), ClientRole: "normal", Generation: 1, GeneratedAt: time.Now()}
			for i := 0; i < 2; i++ {
				id := uuid.NewString()
				v.Repositories = append(v.Repositories, clientview.Repository{RepoID: id, State: "active", Access: "rw", DisplayName: id, URL: "svn+ssh://_filees-data@host/" + id, OwnerRealmID: v.RealmID})
			}
			viewPath := filepath.Join(c.Activation.ServiceWorkingCopy, "clients", v.ClientID, "view.json")
			if _, err := clientview.StoreIfNewer(viewPath, v); err != nil {
				t.Fatal(err)
			}
			req := reservationv1.BatchRequest{Schema: reservationv1.BatchSchema, Scope: reservationv1.BatchScope(c.ServerID, v)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reads := 0
			other := errors.New("source unavailable")
			raw, err := reservationBatchWith(ctx, c, v.ClientID, req, func(ctx context.Context, id string) (reservationv1.Result, error) {
				reads++
				if mode == "other-error" {
					return reservationv1.Result{}, other
				}
				if reads == 2 || (mode == "permanent-change" && reads%2 == 0) {
					if err := (storagewatch.Gate{Root: c.Activation.Root}).WithWriter(ctx, func() error { return nil }); err != nil {
						t.Fatal(err)
					}
					if mode == "authority-changed" {
						v.Generation++
						v.Repositories[0].Access = "r"
						if _, err := clientview.StoreIfNewer(viewPath, v); err != nil {
							t.Fatal(err)
						}
					}
					if mode == "canceled" {
						cancel()
					}
				}
				return reservationv1.Result{Schema: reservationv1.AutolockSchema, RepoID: id, RepositoryState: "active", AsOf: time.Now(), Generation: "1", PathOwnership: &pathownership.Snapshot{RepositoryUUID: id, Revision: 1}}, nil
			})
			if mode == "one-change" {
				if err != nil || reads != 4 {
					t.Fatalf("whole page not retried: reads=%d err=%v", reads, err)
				}
				response, err := reservationv1.ParseBatchResponse(raw)
				if err != nil || len(response.Entries) != 2 {
					t.Fatal("invalid retried page", err)
				}
				return
			}
			if err == nil || len(raw) != 0 {
				t.Fatal("failure emitted a partial/stale ACK")
			}
			switch mode {
			case "authority-changed":
				if reads != 2 || !strings.Contains(err.Error(), "authority changed") {
					t.Fatal("retry reused old authority", reads, err)
				}
			case "permanent-change":
				if reads != 6 || !errors.Is(err, errStateObservationChanged) {
					t.Fatal("retry budget not enforced", reads, err)
				}
			case "other-error":
				if reads != 1 || !errors.Is(err, other) {
					t.Fatal("non-observation error retried", reads, err)
				}
			case "canceled":
				if reads != 2 || !errors.Is(err, context.Canceled) {
					t.Fatal("cancellation ignored", reads, err)
				}
			}
		})
	}
}
