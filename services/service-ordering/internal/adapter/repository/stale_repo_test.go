package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
)

// startedOrder stores an order with one requested resource order and moves it inProgress at at.
func startedOrder(t *testing.T, f fixture, external string, at time.Time) domain.Order {
	t.Helper()
	o, _ := create(t, f.repo, f.run, domain.NewOrder(request(external), t0))
	reqs := domain.PlanResourceRequests(o, t0)
	require.Len(t, reqs, 1)
	_, err := o.Transition(domain.StateInProgress, "", at)
	require.NoError(t, err)
	require.NoError(t, f.run(func(ctx context.Context) error {
		if err := f.repo.CreateRequests(ctx, reqs); err != nil {
			return err
		}
		return f.repo.SaveTransition(ctx, o)
	}))
	return o
}

func TestListInProgressSince_OnlyOrdersInProgressBeforeTheCutoffThatWaitForAnAnswer(t *testing.T) {
	f := newFixture(t)
	old := startedOrder(t, f, "old", t0)
	older := startedOrder(t, f, "older", t0.Add(-time.Hour))
	startedOrder(t, f, "recent", t0.Add(time.Hour))
	// Acknowledged, not started.
	create(t, f.repo, f.run, domain.NewOrder(request("new"), t0.Add(-2*time.Hour)))
	// Started by hand: nothing requested.
	manual, _ := create(t, f.repo, f.run, domain.NewOrder(request("manual"), t0))
	_, err := manual.Transition(domain.StateInProgress, "", t0.Add(-3*time.Hour))
	require.NoError(t, err)
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.SaveTransition(ctx, manual) }))
	// Every resource order answered.
	answered := startedOrder(t, f, "answered", t0.Add(-4*time.Hour))
	reqs, err := f.repo.ListRequests(context.Background(), answered.ID)
	require.NoError(t, err)
	reqs[0].State = domain.RequestCompleted
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.SaveRequest(ctx, reqs[0]) }))

	ids, err := f.repo.ListInProgressSince(context.Background(), t0.Add(time.Minute), 10)
	require.NoError(t, err)
	assert.Equal(t, []string{older.ID, old.ID}, ids, "oldest first")

	ids, err = f.repo.ListInProgressSince(context.Background(), t0.Add(time.Minute), 1)
	require.NoError(t, err)
	assert.Equal(t, []string{older.ID}, ids, "at most the limit")

	ids, err = f.repo.ListInProgressSince(context.Background(), t0, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{older.ID}, ids, "the cutoff itself is not before it")

	boom := failOn(f.db, "query", "service_orders")
	_, err = f.repo.ListInProgressSince(context.Background(), t0, 10)
	assert.ErrorIs(t, err, boom)
}

func TestLockInProgressSince_ReturnsTheOrderOnlyWhileItIsStale(t *testing.T) {
	f := newFixture(t)
	o := startedOrder(t, f, "ext-1", t0)
	cutoff := t0.Add(time.Minute)

	require.NoError(t, f.run(func(ctx context.Context) error {
		got, err := f.repo.LockInProgressSince(ctx, o.ID, cutoff)
		require.NoError(t, err)
		assert.Equal(t, o, got, "with its items")
		return nil
	}))
	for name, c := range map[string]struct {
		id     string
		cutoff time.Time
	}{
		"not past the cutoff": {o.ID, t0},
		"unknown":             {"2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11", cutoff},
	} {
		require.NoError(t, f.run(func(ctx context.Context) error {
			_, err := f.repo.LockInProgressSince(ctx, c.id, c.cutoff)
			assert.ErrorIs(t, err, domain.ErrNotFound, name)
			return nil
		}))
	}

	// An order that left inProgress is not returned.
	require.NoError(t, f.run(func(ctx context.Context) error {
		moved := o
		_, err := moved.Transition(domain.StateFailed, "no", t0.Add(2*time.Minute))
		require.NoError(t, err)
		return f.repo.SaveTransition(ctx, moved)
	}))
	require.NoError(t, f.run(func(ctx context.Context) error {
		_, err := f.repo.LockInProgressSince(ctx, o.ID, cutoff)
		assert.ErrorIs(t, err, domain.ErrNotFound)
		return nil
	}))
}

// TestLockInProgressSince_SkipsARowSomebodyElseHolds is the multi-replica guard: while one
// transaction (an answer being applied, another replica's monitor) holds the row, the lock attempt
// returns at once with not found instead of waiting, and takes the row once it is free.
func TestLockInProgressSince_SkipsARowSomebodyElseHolds(t *testing.T) {
	f := newFixture(t)
	o := startedOrder(t, f, "ext-1", t0)
	cutoff := t0.Add(time.Minute)
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	once := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	t.Cleanup(once)
	go func() {
		done <- f.run(func(ctx context.Context) error {
			if _, err := f.repo.LockInProgressSince(ctx, o.ID, cutoff); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("the holder ended early: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the holder never took the lock")
	}

	// Bounded: a lock attempt that waits for the holder hits the deadline and fails the test
	// (after the holder is released) instead of hanging.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var skipped error
	err := repository.NewTransactionManager(f.db).Run(ctx, func(ctx context.Context) error {
		_, skipped = f.repo.LockInProgressSince(ctx, o.ID, cutoff)
		return nil
	})
	once()
	require.NoError(t, <-done)
	require.NoError(t, err)
	assert.ErrorIs(t, skipped, domain.ErrNotFound, "a held row is skipped, not waited for")

	require.NoError(t, f.run(func(ctx context.Context) error {
		_, err := f.repo.LockInProgressSince(ctx, o.ID, cutoff)
		return err
	}), "free again")
}

func TestLockInProgressSince_DatabaseFailures(t *testing.T) {
	t.Run("the order cannot be read", func(t *testing.T) {
		f := newFixture(t)
		o := startedOrder(t, f, "ext-1", t0)
		boom := failOn(f.db, "query", "service_orders")
		err := f.run(func(ctx context.Context) error {
			_, err := f.repo.LockInProgressSince(ctx, o.ID, t0.Add(time.Minute))
			return err
		})
		assert.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("the items cannot be read", func(t *testing.T) {
		f := newFixture(t)
		o := startedOrder(t, f, "ext-1", t0)
		boom := failOn(f.db, "query", "service_order_items")
		err := f.run(func(ctx context.Context) error {
			_, err := f.repo.LockInProgressSince(ctx, o.ID, t0.Add(time.Minute))
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
}
