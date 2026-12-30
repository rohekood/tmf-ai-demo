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
