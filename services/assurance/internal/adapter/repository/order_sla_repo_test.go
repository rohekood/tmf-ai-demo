package repository_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/assurance/internal/adapter/repository"
	"tmf/services/assurance/internal/core/domain"
)

func orderClock(t *testing.T, due time.Time) domain.OrderSLA {
	t.Helper()
	s, err := domain.NewOrderSLA(domain.PlacedOrder{OrderID: uuid.NewString(), SagaID: "saga-1", CustomerID: "org-1"}, t0, domain.OrderSLARules{"*": time.Hour})
	require.NoError(t, err)
	s.DueAt = due
	return s
}

func createClock(t *testing.T, repo *repository.OrderSLARepo, tm *repository.GormTransactionManager, s domain.OrderSLA) bool {
	t.Helper()
	var inserted bool
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		var err error
		inserted, err = repo.CreateOrderSLA(ctx, s)
		return err
	}))
	return inserted
}

func orderRepo(t *testing.T) (*gorm.DB, *repository.OrderSLARepo, *repository.GormTransactionManager) {
	db := newDB(t)
	return db, repository.NewOrderSLARepo(db), repository.NewTransactionManager(db)
}

func TestOrderSLA_RoundTripsAndIsUniquePerOrder(t *testing.T) {
	_, repo, tm := orderRepo(t)
	s := orderClock(t, t0.Add(time.Hour))

	assert.True(t, createClock(t, repo, tm, s))
	got, err := repo.FindOrderSLA(context.Background(), s.OrderID)
	require.NoError(t, err)
	assert.Equal(t, s, got)
	assert.Nil(t, got.ClosedAt)
	assert.Nil(t, got.BreachedAt)

	again := orderClock(t, t0.Add(9*time.Hour))
	again.OrderID = s.OrderID
	assert.False(t, createClock(t, repo, tm, again), "one clock per order")
	got, err = repo.FindOrderSLA(context.Background(), s.OrderID)
	require.NoError(t, err)
	assert.Equal(t, s.ID, got.ID, "the first clock stands")

	_, err = repo.FindOrderSLA(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestOrderSLA_ConcurrentInsertOfTheSameOrderInsertsOnce(t *testing.T) {
	_, repo, tm := orderRepo(t)
	base := orderClock(t, t0.Add(time.Hour))
	var wg sync.WaitGroup
	var mu sync.Mutex
	inserted := 0
	for i := 0; i < 6; i++ {
		s := base
		s.ID = uuid.NewString()
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := tm.Run(context.Background(), func(ctx context.Context) error {
				ok, err := repo.CreateOrderSLA(ctx, s)
				mu.Lock()
				if ok {
					inserted++
				}
				mu.Unlock()
				return err
			})
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, inserted)
}

func TestOrderSLA_CreateFailures(t *testing.T) {
	db, repo, tm := orderRepo(t)
	_, err := repo.CreateOrderSLA(context.Background(), orderClock(t, t0))
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	boom := failOn(db, "create", "order_slas")
	err = tm.Run(context.Background(), func(ctx context.Context) error {
		_, err := repo.CreateOrderSLA(ctx, orderClock(t, t0))
		return err
	})
	assert.ErrorIs(t, err, boom)
}

func TestOrderSLA_FindAndLockFailures(t *testing.T) {
	db, repo, tm := orderRepo(t)
	err := tm.Run(context.Background(), func(ctx context.Context) error {
		_, err := repo.LockOrderSLA(ctx, uuid.NewString())
		return err
	})
	assert.ErrorIs(t, err, domain.ErrNotFound, "an order without a clock")
	boom := failOn(db, "query", "order_slas")
	_, err = repo.FindOrderSLA(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, boom)
	err = tm.Run(context.Background(), func(ctx context.Context) error {
		_, err := repo.LockOrderSLA(ctx, uuid.NewString())
		return err
	})
	assert.ErrorIs(t, err, boom)
}

func TestOrderSLA_CloseAndBreachAreStored(t *testing.T) {
	_, repo, tm := orderRepo(t)
	ctx := context.Background()
	s := orderClock(t, t0.Add(time.Hour))
	createClock(t, repo, tm, s)

	var locked domain.OrderSLA
	require.NoError(t, tm.Run(ctx, func(ctx context.Context) error {
		var err error
		if locked, err = repo.LockOrderSLA(ctx, s.OrderID); err != nil {
			return err
		}
		assert.True(t, locked.MarkBreached(t0.Add(2*time.Hour)))
		return repo.SaveOrderSLABreach(ctx, locked)
	}))
	got, _ := repo.FindOrderSLA(ctx, s.OrderID)
	require.NotNil(t, got.BreachedAt)
	assert.Equal(t, t0.Add(2*time.Hour), *got.BreachedAt)
	assert.Equal(t, domain.OrderSLAOpen, got.Status)

	require.NoError(t, tm.Run(ctx, func(ctx context.Context) error {
		locked, _ = repo.LockOrderSLA(ctx, s.OrderID)
		assert.True(t, locked.Close(domain.OrderSLAFulfilled, t0.Add(3*time.Hour)))
		return repo.SaveOrderSLAClose(ctx, locked)
	}))
	got, _ = repo.FindOrderSLA(ctx, s.OrderID)
	assert.Equal(t, domain.OrderSLAFulfilled, got.Status)
	require.NotNil(t, got.ClosedAt)
	assert.Equal(t, t0.Add(3*time.Hour), *got.ClosedAt)
	assert.Equal(t, s.CustomerID, got.CustomerID, "an open clock keeps its B2B id when it closes")
	assert.NotEmpty(t, got.CustomerID)
}

func TestOrderSLA_ClosingAPendingRowClearsTheCustomerID(t *testing.T) {
	_, repo, tm := orderRepo(t)
	ctx := context.Background()
	s := pendingRow(t, t0)
	require.NotEmpty(t, s.CustomerID)
	createClock(t, repo, tm, s)
	require.NoError(t, tm.Run(ctx, func(ctx context.Context) error {
		locked, err := repo.LockOrderSLA(ctx, s.OrderID)
		if err != nil {
			return err
		}
		assert.True(t, locked.Close(domain.OrderSLACancelled, t0.Add(time.Hour)))
		return repo.SaveOrderSLAClose(ctx, locked)
	}))
	got, err := repo.FindOrderSLA(ctx, s.OrderID)
	require.NoError(t, err)
	assert.Equal(t, domain.OrderSLACancelled, got.Status)
	assert.Empty(t, got.CustomerID)
}

func TestOrderSLA_SaveFailures(t *testing.T) {
	db, repo, tm := orderRepo(t)
	assert.ErrorIs(t, repo.SaveOrderSLABreach(context.Background(), domain.OrderSLA{}), repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.SaveOrderSLAClose(context.Background(), domain.OrderSLA{}), repository.ErrNoTransaction)
	err := tm.Run(context.Background(), func(ctx context.Context) error {
		return repo.SaveOrderSLAClose(ctx, orderClock(t, t0))
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)
	boom := failOn(db, "update", "order_slas")
	err = tm.Run(context.Background(), func(ctx context.Context) error {
		return repo.SaveOrderSLABreach(ctx, orderClock(t, t0))
	})
	assert.ErrorIs(t, err, boom)
}

func TestOrderSLA_ListOverdueOnlyOpenUnmarkedClocksPastDueOldestFirst(t *testing.T) {
	db, repo, tm := orderRepo(t)
	now := t0.Add(10 * time.Hour)
	late := orderClock(t, now.Add(-time.Hour))
	later := orderClock(t, now.Add(-2*time.Hour))
	createClock(t, repo, tm, late)
	createClock(t, repo, tm, later)
	createClock(t, repo, tm, orderClock(t, now.Add(time.Hour)))
	marked := orderClock(t, now.Add(-3*time.Hour))
	createClock(t, repo, tm, marked)
	require.NoError(t, db.Model(&repository.OrderSLAModel{}).Where("id = ?", marked.ID).Update("breached_at", now).Error)
	for _, status := range []string{domain.OrderSLAFulfilled, domain.OrderSLACancelled} {
		s := orderClock(t, now.Add(-4*time.Hour))
		createClock(t, repo, tm, s)
		require.NoError(t, db.Model(&repository.OrderSLAModel{}).Where("id = ?", s.ID).Update("status", status).Error)
	}

	ids, err := repo.ListOverdueOrders(context.Background(), now, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{later.ID, late.ID}, ids)
	ids, err = repo.ListOverdueOrders(context.Background(), now, 1)
	require.NoError(t, err)
	assert.Equal(t, []string{later.ID}, ids, "the limit bounds a call")

	boom := failOn(db, "query", "order_slas")
	_, err = repo.ListOverdueOrders(context.Background(), now, 10)
	assert.ErrorIs(t, err, boom)
}

func TestOrderSLA_LockOverdueSkipsARowAnotherTransactionHolds(t *testing.T) {
	db, repo, tm := orderRepo(t)
	now := t0.Add(10 * time.Hour)
	s := orderClock(t, now.Add(-time.Hour))
	fresh := orderClock(t, now.Add(time.Hour))
	createClock(t, repo, tm, s)
	createClock(t, repo, tm, fresh)
	lock := func(id string) (domain.OrderSLA, error) {
		var got domain.OrderSLA
		err := tm.Run(context.Background(), func(ctx context.Context) error {
			var err error
			got, err = repo.LockOverdueOrder(ctx, id, now)
			return err
		})
		return got, err
	}

	got, err := lock(s.ID)
	require.NoError(t, err)
	assert.Equal(t, s, got)
	_, err = lock(fresh.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound, "not overdue")
	_, err = lock(uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	holder, release, held := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		held <- tm.Run(context.Background(), func(ctx context.Context) error {
			if _, err := repo.LockOrderSLA(ctx, s.OrderID); err != nil {
				return err
			}
			close(holder)
			<-release
			return nil
		})
	}()
	<-holder
	locked := make(chan error, 1)
	go func() {
		_, err := lock(s.ID)
		locked <- err
	}()
	select {
	case err = <-locked:
	case <-time.After(20 * time.Second):
		err = errors.New("LockOverdueOrder is waiting for the held row")
	}
	close(release)
	require.NoError(t, <-held)
	assert.ErrorIs(t, err, domain.ErrNotFound, "locked by another transaction")

	boom := failOn(db, "query", "order_slas")
	_, err = lock(s.ID)
	assert.ErrorIs(t, err, boom)
}

func pendingRow(t *testing.T, next time.Time) domain.OrderSLA {
	t.Helper()
	s := domain.NewPendingOrderSLA(domain.PlacedOrder{OrderID: uuid.NewString(), SagaID: "saga-1", CustomerID: "org-1"}, t0)
	s.NextAttemptAt = &next
	return s
}

func TestOrderSLA_PendingRoundTripsAndListsOnlyDueOnesOldestFirst(t *testing.T) {
	db, repo, tm := orderRepo(t)
	ctx := context.Background()
	now := t0.Add(time.Hour)
	first := pendingRow(t, now.Add(-2*time.Minute))
	second := pendingRow(t, now.Add(-time.Minute))
	notDue := pendingRow(t, now.Add(time.Minute))
	for _, s := range []domain.OrderSLA{second, first, notDue} {
		assert.True(t, createClock(t, repo, tm, s))
	}
	createClock(t, repo, tm, orderClock(t, now.Add(-time.Hour))) // open: never listed as pending
	got, err := repo.FindOrderSLA(ctx, first.OrderID)
	require.NoError(t, err)
	assert.Equal(t, first, got, "attempts and the next attempt round trip")

	list, err := repo.ListPendingOrders(ctx, now, 10)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, []string{first.ID, second.ID}, []string{list[0].ID, list[1].ID})
	list, err = repo.ListPendingOrders(ctx, now, 1)
	require.NoError(t, err)
	assert.Len(t, list, 1, "the limit bounds a call")

	boom := failOn(db, "query", "order_slas")
	_, err = repo.ListPendingOrders(ctx, now, 10)
	assert.ErrorIs(t, err, boom)
}

// claimPending claims the order in a transaction of its own, as the use case does.
func claimPending(t *testing.T, repo *repository.OrderSLARepo, tm *repository.GormTransactionManager, id string, now, until time.Time) (domain.OrderSLA, error) {
	t.Helper()
	var got domain.OrderSLA
	err := tm.Run(context.Background(), func(ctx context.Context) error {
		var err error
		got, err = repo.ClaimPendingOrder(ctx, id, now, until)
		return err
	})
	return got, err
}

func TestOrderSLA_ClaimMovesTheNextAttemptAndLockPendingNeedsTheClaim(t *testing.T) {
	db, repo, tm := orderRepo(t)
	ctx := context.Background()
	now := t0.Add(time.Hour)
	until := now.Add(domain.OrderLookupClaimLease)
	s := pendingRow(t, now.Add(-time.Minute))
	createClock(t, repo, tm, s)
	lock := func(id string, claimed time.Time) (domain.OrderSLA, error) {
		var got domain.OrderSLA
		err := tm.Run(ctx, func(ctx context.Context) error {
			var err error
			got, err = repo.LockPendingOrder(ctx, id, claimed)
			return err
		})
		return got, err
	}
	_, err := claimPending(t, repo, tm, uuid.NewString(), now, until)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = lock(s.ID, s.NextAttemptAt.UTC())
	require.NoError(t, err, "a row can be locked by its next attempt")
	_, err = claimPending(t, repo, tm, s.ID, now.Add(-time.Hour), until)
	assert.ErrorIs(t, err, domain.ErrNotFound, "not due")

	holder, release, held := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		held <- tm.Run(ctx, func(ctx context.Context) error {
			if _, err := repo.LockOrderSLA(ctx, s.OrderID); err != nil {
				return err
			}
			close(holder)
			<-release
			return nil
		})
	}()
	<-holder
	_, err = claimPending(t, repo, tm, s.ID, now, until)
	_, lockErr := lock(s.ID, *s.NextAttemptAt)
	close(release)
	require.NoError(t, <-held)
	assert.ErrorIs(t, err, domain.ErrNotFound, "a row another transaction holds is skipped, not waited for")
	assert.ErrorIs(t, lockErr, domain.ErrNotFound)

	claimed, err := claimPending(t, repo, tm, s.ID, now, until)
	require.NoError(t, err)
	assert.Equal(t, until, *claimed.NextAttemptAt)
	assert.Equal(t, s.ID, claimed.ID)
	got, err := repo.FindOrderSLA(ctx, s.OrderID)
	require.NoError(t, err)
	assert.Equal(t, until, *got.NextAttemptAt, "the claim is stored")
	assert.Zero(t, got.Attempts, "a claim is not an attempt")
	_, err = claimPending(t, repo, tm, s.ID, now, until.Add(time.Hour))
	assert.ErrorIs(t, err, domain.ErrNotFound, "a claimed row is not claimed again until its lease ends")
	listed, err := repo.ListPendingOrders(ctx, now, 10)
	require.NoError(t, err)
	assert.Empty(t, listed, "and another replica does not list it")
	_, err = lock(s.ID, until.Add(time.Second))
	assert.ErrorIs(t, err, domain.ErrNotFound, "another claim is not this one")

	require.NoError(t, tm.Run(ctx, func(ctx context.Context) error {
		locked, err := repo.LockPendingOrder(ctx, s.ID, until)
		if err != nil {
			return err
		}
		assert.Equal(t, claimed, locked)
		locked.Defer(now)
		return repo.SaveOrderSLAClassification(ctx, locked)
	}))
	got, err = repo.FindOrderSLA(ctx, s.OrderID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Attempts)
	assert.Equal(t, now.Add(domain.OrderLookupDelay(1)), *got.NextAttemptAt)
	_, err = lock(s.ID, until)
	assert.ErrorIs(t, err, domain.ErrNotFound, "the claim is spent")

	require.NoError(t, tm.Run(ctx, func(ctx context.Context) error {
		got.Resolve(domain.OrderSLAUnclassified, now)
		return repo.SaveOrderSLAClassification(ctx, got)
	}))
	got, _ = repo.FindOrderSLA(ctx, s.OrderID)
	assert.Equal(t, domain.OrderSLAUnclassified, got.Status)
	assert.Empty(t, got.CustomerID, "the id is cleared in the row")
	assert.Nil(t, got.NextAttemptAt)
	require.NotNil(t, got.ClosedAt)

	boom := failOn(db, "query", "order_slas")
	_, err = lock(s.ID, until)
	assert.ErrorIs(t, err, boom)
	_, err = claimPending(t, repo, tm, s.ID, now, until)
	assert.ErrorIs(t, err, boom)
	assert.ErrorIs(t, repo.SaveOrderSLAClassification(ctx, got), repository.ErrNoTransaction)
}

func TestOrderSLA_ClaimFailsWhenTheRowCannotBeUpdated(t *testing.T) {
	db, repo, tm := orderRepo(t)
	now := t0.Add(time.Hour)
	s := pendingRow(t, now.Add(-time.Minute))
	createClock(t, repo, tm, s)
	boom := failOn(db, "update", "order_slas")
	_, err := claimPending(t, repo, tm, s.ID, now, now.Add(time.Minute))
	assert.ErrorIs(t, err, boom)
}

func TestOrderSLA_PendingOrderStatsCountsPendingRowsAndFindsTheOldestPlacement(t *testing.T) {
	db, repo, tm := orderRepo(t)
	ctx := context.Background()
	n, oldest, err := repo.PendingOrderStats(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Nil(t, oldest, "no pending row, no age")

	older, newer := pendingRow(t, t0), pendingRow(t, t0.Add(time.Hour))
	older.PlacedAt = t0.Add(-3 * time.Hour)
	newer.PlacedAt = t0.Add(-time.Hour)
	for _, s := range []domain.OrderSLA{newer, older, orderClock(t, t0.Add(time.Hour))} {
		createClock(t, repo, tm, s)
	}
	n, oldest, err = repo.PendingOrderStats(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n, "only pending rows, due or not")
	require.NotNil(t, oldest)
	assert.Equal(t, older.PlacedAt, *oldest)

	boom := failOn(db, "row", "order_slas")
	_, _, err = repo.PendingOrderStats(ctx)
	assert.ErrorIs(t, err, boom)
}

func TestOrderSLA_ActivationKeepsTheDueDateFromThePlacement(t *testing.T) {
	_, repo, tm := orderRepo(t)
	ctx := context.Background()
	s := pendingRow(t, t0)
	createClock(t, repo, tm, s)
	now := t0.Add(time.Hour)
	until := now.Add(time.Minute)
	_, err := claimPending(t, repo, tm, s.ID, now, until)
	require.NoError(t, err)
	require.NoError(t, tm.Run(ctx, func(ctx context.Context) error {
		locked, err := repo.LockPendingOrder(ctx, s.ID, until)
		if err != nil {
			return err
		}
		ok, err := locked.Activate(domain.OrderSLARules{"*": 5 * time.Hour}, now)
		assert.True(t, ok)
		assert.NoError(t, err)
		return repo.SaveOrderSLAClassification(ctx, locked)
	}))
	got, _ := repo.FindOrderSLA(ctx, s.OrderID)
	assert.Equal(t, domain.OrderSLAOpen, got.Status)
	assert.Equal(t, t0.Add(5*time.Hour), got.DueAt)
	ids, _ := repo.ListOverdueOrders(ctx, t0.Add(6*time.Hour), 10)
	assert.Equal(t, []string{s.ID}, ids, "an activated order is watched like any clock")
}

// The tombstone and the clock of one order race on the unique order id: exactly one row, and a
// clock inserted after the tombstone does nothing.
func TestOrderSLA_ATombstoneStopsALaterClockAndTheRaceLeavesOneRow(t *testing.T) {
	_, repo, tm := orderRepo(t)
	ctx := context.Background()
	clock := orderClock(t, t0.Add(time.Hour))
	tomb := domain.NewOrderTombstone(clock.OrderID, domain.OrderSLACancelled, t0)

	assert.True(t, createClock(t, repo, tm, tomb))
	assert.False(t, createClock(t, repo, tm, clock), "the clock of an ended order is not started")
	got, err := repo.FindOrderSLA(ctx, clock.OrderID)
	require.NoError(t, err)
	assert.Equal(t, tomb, got)
	ids, _ := repo.ListOverdueOrders(ctx, t0.Add(9*time.Hour), 10)
	assert.Empty(t, ids, "a tombstone never breaches")

	for i := 0; i < 5; i++ {
		c := orderClock(t, t0.Add(time.Hour))
		tb := domain.NewOrderTombstone(c.OrderID, domain.OrderSLAFulfilled, t0)
		var wg sync.WaitGroup
		var mu sync.Mutex
		inserted := 0
		for _, row := range []domain.OrderSLA{c, tb} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if createClock(t, repo, tm, row) {
					mu.Lock()
					inserted++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		assert.Equal(t, 1, inserted, "exactly one of the clock and the tombstone is stored")
	}
}
