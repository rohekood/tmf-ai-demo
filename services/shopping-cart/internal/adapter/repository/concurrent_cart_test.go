package repository_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/usecase"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runConcurrently starts n goroutines at once and returns the errors they produced.
func runConcurrently(n int, fn func(i int) error) []error {
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = fn(i)
		}(i)
	}
	close(start)
	wg.Wait()
	return errs
}

// Concurrent commands for one cart must not lose updates (GAP-030 follow-up): AddItem and
// RemoveItem are read-modify-write and Save replaces every item row.
func TestManageItems_ConcurrentAddItem_NoLostUpdate(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	uc := usecase.NewManageItemsUseCase(repo, nil)
	ctx := context.Background()

	t.Run("existing cart keeps every added item", func(t *testing.T) {
		const n = 20
		cartID := uuid.New().String()
		require.NoError(t, repo.Save(ctx, &domain.Cart{
			ID: cartID, Status: domain.CartStatusActive, Version: 1,
			ValidForEnd: time.Now().UTC().Add(time.Hour), Items: []domain.CartItem{},
		}, nil))

		for _, err := range runConcurrently(n, func(int) error {
			return uc.AddItem(ctx, cartID, uuid.New().String(), "", 1)
		}) {
			require.NoError(t, err)
		}

		cart, err := repo.Get(ctx, cartID)
		require.NoError(t, err)
		assert.Len(t, cart.Items, n, "every concurrent AddItem must persist")
		assert.Equal(t, 1+n, cart.Version, "every command must bump the version once")

		var events int64
		require.NoError(t, db.Table("outbox_events").
			Where("payload->>'id' = ?", cartID).Count(&events).Error)
		assert.EqualValues(t, n, events, "one outbox event per command")
	})

	t.Run("new cart created by concurrent first commands keeps every item", func(t *testing.T) {
		const n = 10
		cartID := uuid.New().String()

		for _, err := range runConcurrently(n, func(int) error {
			return uc.AddItem(ctx, cartID, uuid.New().String(), "", 1)
		}) {
			require.NoError(t, err)
		}

		cart, err := repo.Get(ctx, cartID)
		require.NoError(t, err)
		assert.Len(t, cart.Items, n)
	})

	t.Run("concurrent RemoveItem removes every item", func(t *testing.T) {
		const n = 10
		cartID := uuid.New().String()
		items := make([]domain.CartItem, n)
		for i := range items {
			items[i] = domain.CartItem{ID: uuid.New().String(), CartID: cartID,
				OfferingID: uuid.New().String(), Quantity: 1, UnitAmount: 1, Currency: "EUR"}
		}
		require.NoError(t, repo.Save(ctx, &domain.Cart{
			ID: cartID, Status: domain.CartStatusActive, Version: 1,
			ValidForEnd: time.Now().UTC().Add(time.Hour), Items: items,
		}, nil))

		for _, err := range runConcurrently(n, func(i int) error {
			return uc.RemoveItem(ctx, cartID, items[i].ID)
		}) {
			require.NoError(t, err)
		}

		cart, err := repo.Get(ctx, cartID)
		require.NoError(t, err)
		assert.Empty(t, cart.Items)
	})
}

func TestWithCartLock_LockFailureAbortsBeforeCallback(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "raw", "pg_advisory_xact_lock")
	repo := repository.NewCartRepository(db)

	called := false
	err := repo.WithCartLock(context.Background(), uuid.New().String(), func(context.Context) error {
		called = true
		return nil
	})
	require.ErrorIs(t, err, errInjected)
	assert.False(t, called, "the callback must not run without the lock")
}

func TestWithCartLock_CallbackErrorRollsBack(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	ctx := context.Background()
	cartID := uuid.New().String()
	boom := errors.New("boom")

	err := repo.WithCartLock(ctx, cartID, func(ctx context.Context) error {
		require.NoError(t, repo.Save(ctx, &domain.Cart{
			ID: cartID, Status: domain.CartStatusActive, Version: 1,
			ValidForEnd: time.Now().UTC().Add(time.Hour),
		}, nil))
		return boom
	})
	require.ErrorIs(t, err, boom)

	cart, err := repo.Get(ctx, cartID)
	require.NoError(t, err)
	assert.Nil(t, cart, "a save inside a failed WithCartLock must roll back")
}

// Get and Save called with the callback's ctx must join the locked transaction: the write is
// visible to a Get inside the callback but not to the plain connection until commit.
func TestWithCartLock_GetAndSaveJoinLockedTransaction(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	ctx := context.Background()
	cartID := uuid.New().String()

	err := repo.WithCartLock(ctx, cartID, func(txCtx context.Context) error {
		require.NoError(t, repo.Save(txCtx, &domain.Cart{
			ID: cartID, Status: domain.CartStatusActive, Version: 1,
			ValidForEnd: time.Now().UTC().Add(time.Hour),
		}, nil))

		inside, err := repo.Get(txCtx, cartID)
		require.NoError(t, err)
		assert.NotNil(t, inside, "Get with the callback ctx must read inside the transaction")

		outside, err := repo.Get(ctx, cartID)
		require.NoError(t, err)
		assert.Nil(t, outside, "Save with the callback ctx must stay uncommitted until fn returns")
		return nil
	})
	require.NoError(t, err)

	cart, err := repo.Get(ctx, cartID)
	require.NoError(t, err)
	assert.NotNil(t, cart, "the write commits when fn returns nil")
}

// The lock is per cart: a command on cart B must complete while cart A's lock is held.
func TestWithCartLock_DifferentCartsDoNotBlock(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	ctx := context.Background()
	cartA, cartB := uuid.New().String(), uuid.New().String()

	held := make(chan struct{})
	release := make(chan struct{})
	aDone := make(chan error, 1)
	go func() {
		aDone <- repo.WithCartLock(ctx, cartA, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	// Always release A, so a failure here cannot leave the goroutine holding the lock.
	defer func() {
		close(release)
		require.NoError(t, <-aDone)
	}()
	<-held

	bDone := make(chan error, 1)
	go func() {
		bDone <- repo.WithCartLock(ctx, cartB, func(context.Context) error { return nil })
	}()
	select {
	case err := <-bDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("WithCartLock on cart B blocked while cart A's lock was held")
	}
}
