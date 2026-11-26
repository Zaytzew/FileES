package main

import (
	"context"
	"errors"
	"filees/pkg/clientprofile"
	"filees/pkg/commit"
	"filees/pkg/reposupervisor"
	v1 "filees/pkg/reservation/v1"
	"filees/pkg/reservationclient"
	"github.com/google/uuid"
	"testing"
	"time"
)

type headTestReader struct {
	*batchTestFetcher
	calls int
	err   error
	hook  func()
	skip  string
}

func (f *headTestReader) FetchHeads(ctx context.Context, q v1.HeadRequest, server, client, realm string) (v1.HeadResponse, error) {
	f.calls++
	if err := q.Validate(); err != nil {
		return v1.HeadResponse{}, err
	}
	if f.hook != nil {
		f.hook()
	}
	if f.err != nil {
		return v1.HeadResponse{}, f.err
	}
	r := v1.HeadResponse{}
	for _, id := range q.IDs {
		row := v1.HeadEntry{ID: id}
		if id != f.skip {
			rev := int64(3)
			row.Revision = &rev
			row.UUID = id
		}
		r.Entries = append(r.Entries, row)
	}
	return r, nil
}
func TestHeadBatchDistributionAndFences(t *testing.T) {
	c, b := batchCoordinatorFixture(t, 55)
	f := &headTestReader{batchTestFetcher: b}
	// Drive deterministic ticks, not a sleep or a live service.
	c.heads.schedule.Close()
	c.newClient = func(clientprofile.Profile) (reservationFetcher, error) { return f, nil }
	v := b.view
	for i := range v.Repositories {
		r := &v.Repositories[i]
		r.URL = "svn://example/" + r.RepoID
		r.Access = "rw"
	}
	peer := v
	peer.ClientID = uuid.NewString()
	peer.RealmID = uuid.NewString()
	c.views["lab"] = v
	c.views["other"] = peer
	c.profiles["other"] = clientprofile.Profile{ClientID: peer.ClientID}
	var first <-chan commit.HeadObservation
	for i, r := range v.Repositories {
		ch, stop := c.subscribeHeads(reposupervisor.Key{ServerID: "lab", RepoID: r.RepoID}, r.URL, time.Hour)
		t.Cleanup(stop)
		if i == 0 {
			first = ch
		}
	}
	r := v.Repositories[0]
	key := reposupervisor.Key{ServerID: "lab", RepoID: r.RepoID}
	other, stop := c.subscribeHeads(reposupervisor.Key{ServerID: "other", RepoID: r.RepoID}, r.URL, time.Hour)
	defer stop()
	c.refreshHeads(t.Context(), "lab")
	if f.calls != 1 || len(first) != 1 || len(other) != 0 {
		t.Fatal("55 subscribers not isolated in one call", f.calls)
	}
	a := <-first
	if !a.Current() || a.Revision != 3 {
		t.Fatal("no current observation")
	}
	c.refreshHeads(t.Context(), "other")
	if len(other) != 1 || f.calls != 2 {
		t.Fatal("second activation not independent")
	}
	f.skip = r.RepoID
	c.refreshHeads(t.Context(), "lab")
	if a.Current() || len(first) != 0 {
		t.Fatal("unknown row reused old answer")
	}
	f.skip = ""
	f.hook = func() { c.mu.Lock(); c.invalidateHeadsLocked("lab"); c.mu.Unlock() }
	c.refreshHeads(t.Context(), "lab")
	if len(first) != 0 {
		t.Fatal("accepted in-flight response across authority change")
	}
	f.hook = nil
	c.refreshHeads(t.Context(), "lab")
	a = <-first
	newer, unsub := c.subscribeHeads(key, r.URL, time.Hour)
	defer unsub()
	if a.Current() {
		t.Fatal("old attachment still valid")
	}
	f.err = errors.New("transport lost")
	c.refreshHeads(t.Context(), "lab")
	n := f.calls
	c.refreshHeads(t.Context(), "lab")
	if len(newer) != 0 || f.calls != n || f.legacyCalls != 0 {
		t.Fatal("loss triggered fallback")
	}
	c.mu.Lock()
	c.heads.servers["lab"].retryAt = time.Time{}
	c.mu.Unlock()
	f.err = reservationclient.ErrBatchUnsupported
	c.refreshHeads(t.Context(), "lab")
	legacy := <-newer
	if legacy.LegacySlot == nil || !legacy.Current() {
		t.Fatal("explicit old server not supported")
	}
	n = f.calls
	c.refreshHeads(t.Context(), "lab")
	if f.calls != n {
		t.Fatal("old server reprobed per tick")
	}
	c.pauseRemoved("lab")
	if legacy.Current() {
		t.Fatal("revocation left legacy active")
	}
}

func TestHeadLegacySlotsBoundCallsPerActivation(t *testing.T) {
	c, b := batchCoordinatorFixture(t, 3)
	c.heads.schedule.Close()
	f := &headTestReader{batchTestFetcher: b, err: reservationclient.ErrBatchUnsupported}
	c.newClient = func(clientprofile.Profile) (reservationFetcher, error) { return f, nil }
	v := b.view
	var chans []<-chan commit.HeadObservation
	for i := range v.Repositories {
		r := &v.Repositories[i]
		r.Access = "rw"
		r.URL = "svn://lab/" + r.RepoID
		ch, stop := c.subscribeHeads(reposupervisor.Key{ServerID: "lab", RepoID: r.RepoID}, r.URL, time.Millisecond*8)
		defer stop()
		chans = append(chans, ch)
	}
	c.views["lab"] = v
	c.refreshHeads(t.Context(), "lab")
	a, bobs, d := <-chans[0], <-chans[1], <-chans[2]
	first, ok := a.LegacySlot(t.Context())
	if !ok {
		t.Fatal("first slot")
	}
	second, ok := bobs.LegacySlot(t.Context())
	if !ok {
		t.Fatal("second slot")
	}
	defer second()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, ok = d.LegacySlot(ctx); ok {
		t.Fatal("third concurrent direct probe")
	}
	first()
	last, ok := d.LegacySlot(t.Context())
	if !ok {
		t.Fatal("freed slot unavailable")
	}
	last()
}

func TestHeadClockUsesWorkingCopyIntervalNotServiceViewInterval(t *testing.T) {
	c, b := batchCoordinatorFixture(t, 1)
	f := &headTestReader{batchTestFetcher: b}
	c.newClient = func(clientprofile.Profile) (reservationFetcher, error) { return f, nil }
	v := b.view
	r := &v.Repositories[0]
	r.URL = "svn://lab/" + r.RepoID
	r.Access = "rw"
	c.views["lab"] = v
	p := c.profiles["lab"]
	p.PollInterval = time.Hour
	c.profiles["lab"] = p
	ch, stop := c.subscribeHeads(reposupervisor.Key{ServerID: "lab", RepoID: r.RepoID}, r.URL, 500*time.Millisecond)
	defer stop()
	for range 2 {
		select {
		case o := <-ch:
			if !o.Current() || o.Revision != 3 {
				t.Fatal("invalid clock delivery")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no automatic WC tick; service-view clock may be in use")
		}
	}
}
