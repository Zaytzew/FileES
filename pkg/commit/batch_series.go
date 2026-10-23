package commit

import (
	"context"

	"filees/pkg/watcher"
)

type automaticBatchKey struct{}

// Per-attempt state, confined to the automatic event-loop call. A follow-up
// bypasses only the size-tier interval, not item quiet periods or admission.
type automaticBatchAttempt struct {
	continuation  bool
	limited       bool
	commitsBefore int64
}

func batchSeriesContinuation(ctx context.Context) bool {
	a, _ := ctx.Value(automaticBatchKey{}).(*automaticBatchAttempt)
	return a != nil && a.continuation
}

func (s *Service) tryAutomaticBatch(ctx context.Context, wc string, continuation bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	a := &automaticBatchAttempt{continuation: continuation}
	err := s.tryCommitMode(context.WithValue(ctx, automaticBatchKey{}, a), wc, false)
	if err != nil {
		return false, err
	}
	// A nil error can mean paused, no eligible work, clean reconciliation,
	// or an empty commit receipt. None of those authorizes a busy retry loop.
	more := ctx.Err() == nil && a.limited && s.commitBatches.Load() > a.commitsBefore && s.stagingLen() > 0
	return more, nil
}

// Bound the event work between publications just like the normal event case.
// In particular, a fresh modification must reach staging before a follow-up
// tests its quiet period. Never hold publication admission across batches.
func queuedBatchEvents(events <-chan watcher.Event) ([]watcher.Event, bool) {
	var batch []watcher.Event
	for len(batch) < 64 {
		select {
		case ev, open := <-events:
			if !open {
				return batch, true
			}
			batch = append(batch, ev)
		default:
			return batch, false
		}
	}
	return batch, false
}
