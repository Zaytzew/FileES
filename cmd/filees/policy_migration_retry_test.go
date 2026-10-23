package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"filees/pkg/commit"
	"filees/pkg/talk"
)

type heldMutex struct{ mu sync.Mutex }

func (m *heldMutex) Lock(ctx context.Context, _ string) (func(), error) {
	m.mu.Lock()
	return m.mu.Unlock, nil
}

// Owner's production, 2026-09-25: the migration deferred on a dirty working
// copy waited for the next repository start although the change that blocked
// it was published minutes later. It now retries after each publication,
// never beside a running commit, and stops once it completes.
func TestDeferredPolicyMigrationRetriesAfterPublicationUnderTheRepositoryMutex(t *testing.T) {
	mutex := &heldMutex{}
	wake := make(chan struct{}, 1)
	calls := make(chan struct{}, 4)
	results := []bool{true, false} // deferred once more, then done
	done := make(chan struct{})
	go func() {
		defer close(done)
		retryEditingPolicyMigration(t.Context(), wake, nil, mutex, "svn://repo", nil, func(context.Context) bool {
			calls <- struct{}{}
			result := results[0]
			results = results[1:]
			return result
		}, talk.With("test"))
	}()

	// The commit that confirmed the publication still holds the mutex.
	unlock, _ := mutex.Lock(t.Context(), "")
	wake <- struct{}{}
	select {
	case <-calls:
		t.Fatal("migration ran beside the commit holding the repository mutex")
	case <-time.After(150 * time.Millisecond):
	}
	unlock()
	<-calls

	wake <- struct{}{}
	<-calls
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("retry did not stop after the migration completed")
	}
}

func TestDeferredPolicyMigrationRetryStopsWithTheInstance(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		retryEditingPolicyMigration(ctx, make(chan struct{}), nil, nil, "", nil, func(context.Context) bool { return true }, talk.With("test"))
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("retry outlived its repository instance")
	}
}

type policyRaceMutex struct{ token chan struct{} }

func (m *policyRaceMutex) Lock(ctx context.Context, _ string) (func(), error) {
	select {
	case m.token <- struct{}{}:
		return func() { <-m.token }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type policyFailureGate struct{ err error }

func (g policyFailureGate) Acquire(context.Context) (func(), error) { return nil, g.err }

func TestDeferredPolicyMigrationRefusalWaitsForAnotherWake(t *testing.T) {
	for _, reason := range []string{"guard", "gate", "cancel"} {
		t.Run(reason, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wake, attempted, done := make(chan struct{}, 1), make(chan struct{}, 4), make(chan struct{})
			guard := func(ctx context.Context, operation func() error) error {
				attempted <- struct{}{}
				if reason == "guard" {
					return errors.New("guard held")
				}
				if reason == "cancel" {
					cancel()
					return ctx.Err()
				}
				return operation()
			}
			go func() {
				defer close(done)
				retryEditingPolicyMigration(ctx, wake, policyFailureGate{errors.New("gate refused")}, nil, "", guard,
					func(context.Context) bool { t.Error("migration crossed a refused guard"); return false }, talk.With("refusal-test"))
			}()
			wake <- struct{}{}
			<-attempted
			select {
			case <-attempted:
				t.Error("failed migration retried without another wake")
			case <-time.After(30 * time.Millisecond):
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("refused migration outlived cancellation")
			}
		})
	}
}

// Force the exact production interleaving: the next publication owns WC,
// migration wakes after the previous batch, then publication asks for repo.
// The migration must never own repo while waiting for WC.
func TestDeferredPolicyMigrationCannotInvertPublicationLocks(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wc := t.TempDir()
	s := &commit.Service{}
	s.BindWorkingCopy("repo", wc)
	mutex := &policyRaceMutex{token: make(chan struct{}, 1)}
	publicationReady, allowPublication := make(chan struct{}), make(chan struct{})
	publicationDone := make(chan error, 1)
	go func() {
		publicationDone <- s.WithWorkingCopyWrite(ctx, wc, func() error {
			close(publicationReady)
			<-allowPublication
			unlock, err := mutex.Lock(ctx, "svn://repo")
			if err == nil {
				unlock()
			}
			return err
		})
	}()
	<-publicationReady
	guardEntered, migrated, done := make(chan struct{}), make(chan struct{}, 1), make(chan struct{})
	wake := make(chan struct{}, 1)
	go func() {
		defer close(done)
		retryEditingPolicyMigration(ctx, wake, nil, mutex, "svn://repo", func(ctx context.Context, operation func() error) error {
			close(guardEntered)
			return s.WithWorkingCopyWrite(ctx, wc, operation)
		}, func(context.Context) bool { migrated <- struct{}{}; return false }, talk.With("race-test"))
	}()
	wake <- struct{}{}
	<-guardEntered
	close(allowPublication)
	select {
	case err := <-publicationDone:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(time.Second):
		t.Error("publication and policy migration deadlocked on reversed WC/repo locks")
	}
	select {
	case <-migrated:
	case <-time.After(time.Second):
		t.Error("migration did not complete after the publication released WC")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("migration did not stop")
	}
	// A successful run must leave the repository gate available.
	select {
	case mutex.token <- struct{}{}:
		<-mutex.token
	default:
		t.Fatal("repository gate leaked")
	}
}
