package clientupdate

import (
	"filees/internal/releaseenvelope"
	"strconv"
)

// ObserveRunningRelease records a release installed outside the channel (MSI or
// manual desktop installation), before any network check. Development stamps
// deliberately establish no permanent floor. A running version proves neither
// a release ID nor a security epoch; those remain signed-channel receipts.
func (service *Service) ObserveRunningRelease() error {
	service.mu.Lock()
	defer service.mu.Unlock()
	_, err := service.loadObservedState()
	return err
}

func (service *Service) loadObservedState() (State, error) {
	state, err := service.State.Load()
	if err != nil {
		return State{}, err
	}
	version := canonicalClientVersion(service.CurrentVersion)
	sequence := runningReleaseSequence(version)
	if sequence == 0 || sequence <= state.HighestSequence {
		return state, nil
	}
	state.HighestSequence = sequence
	// The previous ID names the old sequence. Do not manufacture a new ID from
	// a number: rN, rN-beta, etc. cannot be inferred from a binary version.
	state.ReleaseID = ""
	state.InstalledVersion = version
	if err := service.State.Save(state); err != nil {
		return State{}, err
	}
	return state, nil
}

func runningReleaseSequence(version string) uint64 {
	parts, ok := numericClientVersionParts(version)
	if !ok || len(parts) != 4 {
		return 0
	}
	sequence, err := strconv.ParseUint(parts[3], 10, 64)
	if err != nil {
		return 0
	}
	return sequence
}

// An older signed channel can truthfully be displayed as "current" when the
// running release already reaches the durable floor. It authorizes no install.
// Reinstalling an older MSI does not satisfy this exception. Epoch rollback,
// same-sequence forks and inconsistent version/sequence ordering still refuse.
func (service *Service) olderChannelAlreadySuperseded(state State, resolved *releaseenvelope.Resolved) bool {
	if resolved == nil || resolved.Envelope == nil || resolved.Manifest == nil {
		return false
	}
	current := canonicalClientVersion(service.CurrentVersion)
	comparison, comparable := compareNumericClientVersions(resolved.Manifest.Version, current)
	return runningReleaseSequence(current) >= state.HighestSequence && state.HighestSequence > 0 &&
		resolved.Envelope.Sequence < state.HighestSequence && resolved.Envelope.SecurityEpoch >= state.SecurityEpoch && comparable && comparison < 0
}
