package passport

import (
	"context"
	"testing"
	"time"

	"filees/pkg/client"
)

func TestHeartbeatRenewalKeepsAFullTickOfSafetyMargin(t *testing.T) {
	for _, interval := range []time.Duration{5 * time.Minute, 14 * time.Minute} {
		t.Run(interval.String(), func(t *testing.T) {
			f := newPendingFixture(t)
			m, err := Open(f.store, f.instance, f.backend, Config{Now: func() time.Time { return f.now }, HeartbeatInterval: interval})
			if err != nil {
				t.Fatal(err)
			}
			if m.heartbeatPeriod() > 5*time.Minute {
				t.Fatal("tick can skip the safety window")
			}
			first := f.acquire(t, m)
			// A lease acquired just after a timer tick must not wait until
			// three seconds before expiry, even with an unsafe configured tick.
			f.now = first.IssuedAt.Add(10*time.Minute - 3*time.Second)
			if err := m.Heartbeat(t.Context()); err != nil {
				t.Fatal(err)
			}
			if f.transport.calls != 1 || f.cli.locks != 2 || !m.Snapshot()[0].ExpiresAt.After(first.ExpiresAt) {
				t.Fatal("renewal was deferred until the last seconds of the old lease")
			}
		})
	}
}

type timingReleaseBackend struct {
	*releaseBackend
	advance func()
}

func (b *timingReleaseBackend) Inspect(ctx context.Context, path string) (*Lock, error) {
	b.advance()
	return b.fakeBackend.Inspect(ctx, path)
}

func TestHeartbeatExpiryDuringInspectionStillUsesDurableRelease(t *testing.T) {
	for _, hardExpiry := range []bool{false, true} {
		t.Run(map[bool]string{false: "close-grace", true: "hard-expiry"}[hardExpiry], func(t *testing.T) {
			m, b, path := releaseFixture(t)
			now := time.Now().UTC()
			p := m.passports[path]
			if hardExpiry {
				p.HardExpiresAt = now.Add(time.Second)
			} else {
				p.CloseAfter = now.Add(time.Second)
			}
			m.passports[path] = p
			m.cfg.Now = func() time.Time { return now }
			m.backend = &timingReleaseBackend{releaseBackend: b, advance: func() { now = now.Add(2 * time.Second) }}
			b.release = func(_, token string) (*client.LockReleaseReceipt, string, error) {
				reopened, err := Open(m.storePath, m.instanceUID, b, Config{})
				if err != nil || reopened.Snapshot()[0].State != StateReleasing {
					t.Fatal("release preceded durable fence", err)
				}
				return &client.LockReleaseReceipt{Token: token, State: "released"}, "", nil
			}
			if err := m.Heartbeat(t.Context()); err != nil {
				t.Fatal(err)
			}
			if b.calls != 1 || b.unlocks != 0 || len(m.Snapshot()) != 0 {
				t.Fatal("expiry after IO bypassed exact-token release")
			}
		})
	}
}
