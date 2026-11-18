package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"filees/pkg/client"
	"filees/pkg/clientprofile"
	"filees/pkg/clientview"
	"filees/pkg/config"
	"filees/pkg/pathownership"
	"filees/pkg/reposupervisor"
	reservationv1 "filees/pkg/reservation/v1"
	"github.com/google/uuid"
)

type ownershipSVN struct {
	client.Client
	revision    int64
	uuid        string
	onInfo      func()
	revisionErr error
	infoErr     error
	onRevision  func()
}

func (c ownershipSVN) Revision(context.Context, string) (int64, error) {
	if c.onRevision != nil {
		c.onRevision()
	}
	return c.revision, c.revisionErr
}

func TestHeartbeatObservationUsesCacheWithoutHEADAndKeepsAge(t *testing.T) {
	c := newReservationProjectionCoordinator(t.Context(), nil)
	defer c.Close()
	repo := config.Repo{ID: uuid.NewString(), ServerID: "lab", RealmID: uuid.NewString(), LocalPath: t.TempDir()}
	incarnation := uuid.NewString()
	started := time.Now().Add(-20 * time.Second)
	c.views[repo.ServerID] = clientview.View{RealmID: repo.RealmID, Generation: 1}
	key := reposupervisor.Key{ServerID: repo.ServerID, RepoID: repo.ID}
	c.results[key] = cachedReservationResult{present: true, receivedAt: started, result: reservationv1.Result{
		Schema: reservationv1.AutolockSchema, RepoID: repo.ID, RepositoryState: "active", ViewGeneration: 1,
		PathOwnership: &pathownership.Snapshot{RepositoryUUID: incarnation, Revision: 3},
		Reservations:  []reservationv1.Reservation{{Path: "a", Token: "t", OwnerID: "o", Comment: "c"}},
	}}
	s := ownershipSVN{uuid: incarnation, onRevision: func() { t.Fatal("heartbeat opened a HEAD request") }}
	view, err := c.HeartbeatOwnership(t.Context(), repo, s)
	if err != nil || !view.ObservedAt.Equal(started) || view.Holds["a"].Comment != "c" || view.Holds["a"].Owner != "o" {
		t.Fatalf("heartbeat view = %+v, %v", view, err)
	}
	s.onInfo = func() { c.mu.Lock(); c.profileEpochs[repo.ServerID]++; c.mu.Unlock() }
	if _, err := c.HeartbeatOwnership(t.Context(), repo, s); err == nil {
		t.Fatal("reactivation during local check accepted")
	}
}
func (c ownershipSVN) GetInfo(context.Context, string) (string, error) {
	if c.onInfo != nil {
		c.onInfo()
	}
	return "Repository UUID: " + c.uuid + "\n", c.infoErr
}

func TestOwnershipRechecksReplacementObservationOnce(t *testing.T) {
	for _, tc := range []struct {
		name, wantError string
		heartbeat       bool
		wantInfo        int
	}{
		{name: "new HEAD and owner", wantInfo: 2},
		{name: "heartbeat", heartbeat: true, wantInfo: 2},
		{name: "replacement HEAD mismatch", wantError: "revision_mismatch", wantInfo: 1},
		{name: "replacement incarnation mismatch", wantError: "working_copy_incarnation_mismatch", wantInfo: 2},
		{name: "replacement expired", wantError: "observation_expired", wantInfo: 1},
		{name: "second replacement", wantError: "observation_changed", wantInfo: 2},
		{name: "reactivation during retry", wantError: "activation_changed", wantInfo: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newReservationProjectionCoordinator(t.Context(), nil)
			defer c.Close()
			repo := config.Repo{ID: uuid.NewString(), ServerID: "lab", RealmID: uuid.NewString(), LocalPath: t.TempDir()}
			key := reposupervisor.Key{ServerID: repo.ServerID, RepoID: repo.ID}
			incarnation := uuid.NewString()
			nextOwner := uuid.NewString()
			started := time.Now().Add(-2 * time.Second)
			replaced := started.Add(time.Second)
			c.views[repo.ServerID] = clientview.View{RealmID: repo.RealmID, Generation: 1}
			initial := cachedReservationResult{present: true, receivedAt: started, result: reservationv1.Result{
				Schema: reservationv1.AutolockSchema, RepoID: repo.ID, RepositoryState: "active", ViewGeneration: 1,
				PathOwnership: &pathownership.Snapshot{RepositoryUUID: incarnation, Revision: 3},
			}}
			c.results[key] = initial
			svn := &replacementOwnershipSVN{head: 3, uuid: incarnation}
			svn.onInfo = func() {
				c.mu.Lock()
				defer c.mu.Unlock()
				next := initial
				next.receivedAt = replaced
				next.result.PathOwnership = &pathownership.Snapshot{RepositoryUUID: incarnation, Revision: 4,
					Entries: []pathownership.Entry{{Path: "a", Object: pathownership.Object{Kind: "file"}, OwnerRealmID: nextOwner}}}
				if svn.infos == 1 {
					if tc.name == "replacement incarnation mismatch" {
						next.result.PathOwnership.RepositoryUUID = uuid.NewString()
					}
					if tc.name != "replacement HEAD mismatch" {
						svn.head = 4
					}
					c.results[key] = next
				} else if tc.name == "second replacement" {
					next.receivedAt = replaced.Add(time.Millisecond)
					c.results[key] = next
				} else if tc.name == "reactivation during retry" {
					c.profileEpochs[repo.ServerID]++
				}
			}
			// Expiration cannot occur only after the retry starts in real time
			// without a lengthy sleep. Use a stale replacement instead: it
			// must be refused by the final gate, with no repeat SVN call.
			if tc.name == "replacement expired" {
				replaced = started.Add(-2 * time.Minute)
			}
			read := c.Ownership
			if tc.heartbeat {
				read = c.HeartbeatOwnership
			}
			got, err := read(t.Context(), repo, svn)
			if tc.wantError == "" {
				if err != nil || got.Owners["a"] != nextOwner || !got.ObservedAt.Equal(replaced) {
					t.Fatalf("want the fully checked replacement, got %+v, %v", got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) || got.Owners != nil {
				t.Fatalf("wanted no ownership proof and %q, got %+v, %v", tc.wantError, got, err)
			}
			wantHeads := 2
			if tc.heartbeat {
				wantHeads = 0
			} else if tc.name == "replacement expired" {
				wantHeads = 1
			}
			if svn.heads != wantHeads || svn.infos != tc.wantInfo {
				t.Fatalf("HEAD=%d info=%d; want %d/%d", svn.heads, svn.infos, wantHeads, tc.wantInfo)
			}
		})
	}
}

type replacementOwnershipSVN struct {
	client.Client
	head         int64
	uuid         string
	heads, infos int
	onInfo       func()
}

func (s *replacementOwnershipSVN) Revision(context.Context, string) (int64, error) {
	s.heads++
	return s.head, nil
}

func (s *replacementOwnershipSVN) GetInfo(context.Context, string) (string, error) {
	s.infos++
	s.onInfo()
	return "Repository UUID: " + s.uuid + "\n", nil
}

func TestOwnershipDiagnosticPreservesEveryGateAndCancellation(t *testing.T) {
	workerFailure := errors.New("authenticated worker request exceeds size limit")
	repo := config.Repo{ID: uuid.NewString(), ServerID: "lab", RealmID: uuid.NewString(), RepoURL: "svn://example/repo", LocalPath: t.TempDir()}
	incarnation := uuid.NewString()
	for _, tc := range []struct {
		reason string
		change func(*reservationProjectionCoordinator, *cachedReservationResult, *ownershipSVN)
	}{
		{"view_missing", func(c *reservationProjectionCoordinator, _ *cachedReservationResult, _ *ownershipSVN) {
			delete(c.views, "lab")
		}},
		{"realm_mismatch", func(c *reservationProjectionCoordinator, _ *cachedReservationResult, _ *ownershipSVN) {
			c.views["lab"] = clientview.View{RealmID: uuid.NewString()}
		}},
		{"state_lane_paused", func(c *reservationProjectionCoordinator, _ *cachedReservationResult, _ *ownershipSVN) {
			c.paused["lab"] = true
		}},
		{"activation_mismatch", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.profileEpoch++
		}},
		{"observation_missing", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.present = false
		}},
		{"state_lane_offline", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.offline = true
			r.offlineCause = workerFailure
		}},
		{"client_detached", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.detached = true
		}},
		{"receipt_missing", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.receivedAt = time.Time{}
		}},
		{"receipt_in_future", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.receivedAt = time.Now().Add(time.Hour)
		}},
		{"observation_expired", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.receivedAt = time.Now().Add(-time.Hour)
		}},
		{"ownership_schema_unavailable", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.result.Schema = reservationv1.Schema
		}},
		{"repository_mismatch", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.result.RepoID = uuid.NewString()
		}},
		{"repository_not_active", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.result.RepositoryState = "deleted"
		}},
		{"server_state_unknown", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.result.Unknown = true
		}},
		{"server_state_stale", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.result.Stale = true
		}},
		{"ownership_snapshot_missing", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.result.PathOwnership = nil
		}},
		{"view_generation_behind", func(_ *reservationProjectionCoordinator, r *cachedReservationResult, _ *ownershipSVN) {
			r.result.ViewGeneration = 1
		}},
		{"revision_mismatch", func(_ *reservationProjectionCoordinator, _ *cachedReservationResult, s *ownershipSVN) { s.revision = 4 }},
		{"working_copy_incarnation_mismatch", func(_ *reservationProjectionCoordinator, _ *cachedReservationResult, s *ownershipSVN) {
			s.uuid = uuid.NewString()
		}},
		{"head_read_failed", func(_ *reservationProjectionCoordinator, _ *cachedReservationResult, s *ownershipSVN) {
			s.revisionErr = context.Canceled
		}},
		{"working_copy_info_failed", func(_ *reservationProjectionCoordinator, _ *cachedReservationResult, s *ownershipSVN) {
			s.infoErr = context.Canceled
		}},
		{"after_svn_check: activation_changed", func(c *reservationProjectionCoordinator, _ *cachedReservationResult, s *ownershipSVN) {
			s.onInfo = func() { c.mu.Lock(); c.profileEpochs["lab"]++; c.mu.Unlock() }
		}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			c := newReservationProjectionCoordinator(t.Context(), nil)
			defer c.Close()
			c.views["lab"] = clientview.View{RealmID: repo.RealmID, Generation: 2}
			r := cachedReservationResult{present: true, receivedAt: time.Now(), result: reservationv1.Result{Schema: reservationv1.AutolockSchema, RepoID: repo.ID, RepositoryState: "active", ViewGeneration: 2, PathOwnership: &pathownership.Snapshot{RepositoryUUID: incarnation, Revision: 3}}}
			s := ownershipSVN{revision: 3, uuid: incarnation}
			tc.change(c, &r, &s)
			c.results[reposupervisor.Key{ServerID: "lab", RepoID: repo.ID}] = r
			_, err := c.Ownership(t.Context(), repo, s)
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("wanted %q got %v", tc.reason, err)
			}
			if (s.revisionErr != nil || s.infoErr != nil) && !errors.Is(err, context.Canceled) {
				t.Fatal("lost wrapped cancellation")
			}
			if tc.reason == "state_lane_offline" && !errors.Is(err, workerFailure) {
				t.Fatal("worker failure lost behind generic offline", err)
			}
			// The observational heartbeat must keep all binding gates, but
			// deliberately does not spend a session checking unrelated HEAD.
			if tc.reason != "head_read_failed" && tc.reason != "revision_mismatch" && tc.reason != "after_svn_check: activation_changed" {
				_, err := c.HeartbeatOwnership(t.Context(), repo, s)
				if err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("heartbeat wanted %q got %v", tc.reason, err)
				}
			}
		})
	}
}

func TestDaemonOwnershipRequiresFreshBoundBrokerState(t *testing.T) {
	c := newReservationProjectionCoordinator(t.Context(), nil)
	defer c.Close()
	repo := config.Repo{ID: uuid.NewString(), ServerID: "lab", RealmID: uuid.NewString(), RepoURL: "svn://example/repo", LocalPath: t.TempDir()}
	key := reposupervisor.Key{ServerID: repo.ServerID, RepoID: repo.ID}
	incarnation := uuid.NewString()
	c.views["lab"] = clientview.View{RealmID: repo.RealmID, Generation: 2}
	valid := cachedReservationResult{present: true, receivedAt: time.Now(), result: reservationv1.Result{Schema: reservationv1.AutolockSchema, RepoID: repo.ID, RepositoryState: "active", ViewGeneration: 2, PathOwnership: &pathownership.Snapshot{RepositoryUUID: incarnation, Revision: 3, Entries: []pathownership.Entry{{Path: "a", Object: pathownership.Object{Kind: "file"}, OwnerRealmID: repo.RealmID}}}}}
	svn := ownershipSVN{revision: 3, uuid: incarnation}
	for _, tc := range []struct {
		name    string
		change  func(*cachedReservationResult, *ownershipSVN)
		allowed bool
	}{
		{"fresh", func(*cachedReservationResult, *ownershipSVN) {}, true},
		{"offline", func(r *cachedReservationResult, _ *ownershipSVN) { r.offline = true }, false},
		{"old profile", func(r *cachedReservationResult, _ *ownershipSVN) { r.profileEpoch = 99 }, false},
		{"stale", func(r *cachedReservationResult, _ *ownershipSVN) { r.result.Stale = true }, false},
		{"expired", func(r *cachedReservationResult, _ *ownershipSVN) { r.receivedAt = time.Now().Add(-2 * time.Minute) }, false},
		{"old view", func(r *cachedReservationResult, _ *ownershipSVN) { r.result.ViewGeneration = 1 }, false},
		{"legacy", func(r *cachedReservationResult, _ *ownershipSVN) { r.result.Schema = reservationv1.Schema }, false},
		{"new commit", func(_ *cachedReservationResult, s *ownershipSVN) { s.revision = 4 }, false},
		{"different WC incarnation", func(_ *cachedReservationResult, s *ownershipSVN) { s.uuid = uuid.NewString() }, false},
		{"reactivation during SVN check", func(_ *cachedReservationResult, s *ownershipSVN) {
			s.onInfo = func() {
				c.mu.Lock()
				c.profileEpochs[repo.ServerID]++
				c.mu.Unlock()
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s := valid, svn
			tc.change(&r, &s)
			c.mu.Lock()
			c.results[key] = r
			c.mu.Unlock()
			got, err := c.Ownership(t.Context(), repo, s)
			if (err == nil) != tc.allowed {
				t.Fatalf("allowed=%v err=%v", tc.allowed, err)
			}
			if tc.allowed && got.Owners["a"] != repo.RealmID {
				t.Fatal(got)
			}
		})
	}
}

type delayedOwnershipFetcher struct {
	started chan struct{}
	release chan struct{}
	result  reservationv1.Result
}

func (f *delayedOwnershipFetcher) Fetch(context.Context, string) (reservationv1.Result, error) {
	close(f.started)
	<-f.release
	return f.result, nil
}

func TestOwnershipRejectsInflightResponseAcrossProfileABA(t *testing.T) {
	c := newReservationProjectionCoordinator(t.Context(), nil)
	defer c.Close()
	repoID := uuid.NewString()
	profile := clientprofile.Profile{ServerID: "lab", ClientID: "original"}
	c.profiles["lab"] = profile
	c.started["lab"] = true // drive refresh explicitly, no periodic goroutine
	c.views["lab"] = clientview.View{Repositories: []clientview.Repository{{RepoID: repoID, State: "active"}}}
	f := &delayedOwnershipFetcher{started: make(chan struct{}), release: make(chan struct{}), result: testReservationResult(repoID)}
	c.newClient = func(clientprofile.Profile) (reservationFetcher, error) { return f, nil }
	done := make(chan struct{})
	go func() { defer close(done); c.refresh(t.Context(), "lab") }()
	<-f.started
	replacement := profile
	replacement.ClientID = "replacement"
	c.UpdateProfile(replacement)
	c.UpdateProfile(profile)
	close(f.release)
	<-done
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.results[reposupervisor.Key{ServerID: "lab", RepoID: repoID}].present {
		t.Fatal("previous activation repopulated the ownership cache")
	}
}
