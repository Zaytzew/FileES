package passport

import "time"

// A configured tick close to TTL cannot provide a safe renewal opportunity.
// Keep at least three opportunities per lease; normal/default cadence is unchanged.
func (m *Manager) heartbeatPeriod() time.Duration {
	period := m.cfg.HeartbeatInterval
	if limit := m.cfg.TTL / 3; limit > 0 && period > limit {
		period = limit
	}
	return period
}

// A fixed-phase timer can miss a one-tick renewal window by an arbitrarily
// small amount. Start in a two-tick window, leaving at least one full tick for
// live inspection and control-plane IO. This never extends server authority.
func (m *Manager) renewalDue(p Passport, now time.Time) bool {
	period := m.heartbeatPeriod()
	return !now.Before(p.ExpiresAt.Add(-period).Add(-period))
}
