package repository_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"
	"tmf/services/shopping-cart/internal/usecase"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// barrier releases its waiters once n of them have arrived. Both sides honour ctx, so an infra
// failure (a first lock that errors before the callback, or a slow database) fails the test
// instead of hanging it.
type barrier struct {
	arrived chan struct{}
	release chan struct{}
	done    chan struct{} // closed when the watcher goroutine has exited
}

func newBarrier(ctx context.Context, n int) *barrier {
	b := &barrier{arrived: make(chan struct{}, n), release: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(b.done)
		for i := 0; i < n; i++ {
			select {
			case <-b.arrived:
			case <-ctx.Done():
				return
			}
		}
		close(b.release)
	}()
	return b
}

// await reports arrival and blocks until everyone arrived, or returns ctx.Err() once ctx is done.
func (b *barrier) await(ctx context.Context) error {
	b.arrived <- struct{}{}
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestBarrier(t *testing.T) {
	t.Run("releases every waiter once all have arrived", func(t *testing.T) {
		ctx := context.Background()
		b := newBarrier(ctx, 2)
		errs := runConcurrently(2, func(int) error { return b.await(ctx) })
		assert.NoError(t, errs[0])
		assert.NoError(t, errs[1])
		<-b.done
	})

	t.Run("a cancelled ctx returns instead of hanging", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		b := newBarrier(ctx, 2) // the second participant never arrives
		// Only one waiter arrives, so release is never closed: only ctx.Done can end the wait.
		require.ErrorIs(t, b.await(ctx), context.Canceled)
		select {
		case <-b.done:
		case <-time.After(10 * time.Second):
			t.Fatal("the watcher goroutine did not exit on a cancelled ctx")
		}
		select {
		case <-b.release:
			t.Fatal("release must not be closed when not everyone arrived")
		default:
		}
	})
}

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

// pricedOffering syncs a price for a fresh offering, as the catalog event does: AddItem without a
// qualification session refuses an offering that has none.
func pricedOffering(t *testing.T, repo ports.CartRepository) string {
	t.Helper()
	id := uuid.New().String()
	require.NoError(t, repo.UpsertPrice(context.Background(), &domain.ProductPrice{ID: id, UnitAmount: 5, Currency: "EUR", UpdatedAt: time.Now().UTC()}))
	return id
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
			return uc.AddItem(ctx, cartID, "", pricedOffering(t, repo), "", 1)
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
			return uc.AddItem(ctx, cartID, "", pricedOffering(t, repo), "", 1)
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
	cartA, cartB := orderedCartIDs()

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

func seedCart(t *testing.T, repo interface {
	Save(context.Context, *domain.Cart, []domain.OutboxEvent) error
}, items ...domain.CartItem) *domain.Cart {
	t.Helper()
	id := uuid.New().String()
	for i := range items {
		items[i].CartID = id
	}
	cart := &domain.Cart{ID: id, Status: domain.CartStatusActive, Version: 1,
		ValidForEnd: time.Now().UTC().Add(time.Hour), Items: items}
	require.NoError(t, repo.Save(context.Background(), cart, nil))
	return cart
}

func seedItem() domain.CartItem {
	return domain.CartItem{ID: uuid.New().String(), OfferingID: uuid.New().String(),
		Quantity: 1, UnitAmount: 1, Currency: "EUR"}
}

// UpdatePrice racing AddItem: whichever runs first, the other must see its result. Added item
// is never lost, and the price is applied exactly when the update ran before AddItem bumped the
// version (otherwise it is discarded as stale).
func TestUpdatePrice_ConcurrentWithAddItem_NoLostUpdate(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	add := usecase.NewManageItemsUseCase(repo, nil)
	price := usecase.NewUpdatePriceUseCase(repo)
	ctx := context.Background()

	for round := 0; round < 10; round++ {
		priced := seedItem()
		cart := seedCart(t, repo, priced)

		errs := runConcurrently(2, func(i int) error {
			if i == 0 {
				return add.AddItem(ctx, cart.ID, "", pricedOffering(t, repo), "", 1)
			}
			return price.UpdatePrice(ctx, ports.UpdateCartPriceCommand{
				CartID: cart.ID, ForVersion: 1, Total: 5, Currency: "EUR",
				Items: []ports.ItemPriceDTO{{ItemID: priced.ID, UnitAmount: 5, Currency: "EUR"}},
			})
		})
		for _, err := range errs {
			require.NoError(t, err)
		}

		got, err := repo.Get(ctx, cart.ID)
		require.NoError(t, err)
		require.Len(t, got.Items, 2, "the added item must survive the price update")
		assert.Equal(t, 2, got.Version)

		var pricedEvents int64
		require.NoError(t, db.Table("outbox_events").
			Where("payload->>'id' = ? AND topic = ?", cart.ID, rabbitmq.EvtCartSessionPriced).
			Count(&pricedEvents).Error)
		var sum float64
		for _, it := range got.Items {
			sum += it.UnitAmount * float64(it.Quantity)
			if it.ID == priced.ID && pricedEvents == 1 {
				assert.EqualValues(t, 5, it.UnitAmount, "an applied price update must persist")
			}
			if it.ID == priced.ID && pricedEvents == 0 {
				assert.EqualValues(t, 1, it.UnitAmount, "a stale price update must not be applied")
			}
		}
		assert.EqualValues(t, sum, got.TotalPriceAmount, "total must match the persisted items")
	}
}

// A mix of AddItem and RemoveItem on one cart: every add persists, every remove applies.
func TestManageItems_ConcurrentAddAndRemove_NoLostUpdate(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	uc := usecase.NewManageItemsUseCase(repo, nil)
	ctx := context.Background()

	const n = 8
	existing := make([]domain.CartItem, 2*n)
	for i := range existing {
		existing[i] = seedItem()
	}
	cart := seedCart(t, repo, existing...)
	removed := existing[:n]

	for _, err := range runConcurrently(2*n, func(i int) error {
		if i < n {
			return uc.RemoveItem(ctx, cart.ID, removed[i].ID)
		}
		return uc.AddItem(ctx, cart.ID, "", pricedOffering(t, repo), "", 1)
	}) {
		require.NoError(t, err)
	}

	got, err := repo.Get(ctx, cart.ID)
	require.NoError(t, err)
	assert.Len(t, got.Items, 2*n, "n items removed and n added")
	assert.Equal(t, 1+2*n, got.Version)
	ids := map[string]bool{}
	for _, it := range got.Items {
		ids[it.ID] = true
	}
	for _, it := range removed {
		assert.False(t, ids[it.ID], "removed item %s must stay removed", it.ID)
	}
	for _, it := range existing[n:] {
		assert.True(t, ids[it.ID], "untouched item %s must survive", it.ID)
	}
}

// orderedCartIDs returns two fresh cart ids with lo < hi, the order nested locks must follow.
func orderedCartIDs() (lo, hi string) {
	lo, hi = uuid.New().String(), uuid.New().String()
	if lo > hi {
		lo, hi = hi, lo
	}
	return lo, hi
}

// Locking several carts must follow ascending id order, or two commands taking A->B and B->A
// deadlock (40P01). The rule is enforced: an out-of-order nested lock fails with ErrLockOrder
// before it reaches the database, so the opposite order can never be half of a deadlock.
func TestWithCartLock_NestedLocksMustAscend(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	lo, hi := orderedCartIDs()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t.Run("descending order is rejected without running the callback", func(t *testing.T) {
		err := repo.WithCartLock(ctx, hi, func(outer context.Context) error {
			return repo.WithCartLock(outer, lo, func(context.Context) error {
				t.Fatal("callback must not run for an out-of-order lock")
				return nil
			})
		})
		require.ErrorIs(t, err, repository.ErrLockOrder)
		assert.True(t, rabbitmq.IsPermanent(err), "an ordering bug is not retryable")
	})

	t.Run("ascending order and re-locking a held cart are allowed", func(t *testing.T) {
		err := repo.WithCartLock(ctx, lo, func(outer context.Context) error {
			return repo.WithCartLock(outer, hi, func(inner context.Context) error {
				// lo is already held, so asking for it again is not a new, lower lock.
				return repo.WithCartLock(inner, lo, func(context.Context) error { return nil })
			})
		})
		require.NoError(t, err)
	})

	t.Run("concurrent commands both ascending never deadlock", func(t *testing.T) {
		errs := runConcurrently(8, func(int) error {
			return repo.WithCartLock(ctx, lo, func(outer context.Context) error {
				return repo.WithCartLock(outer, hi, func(context.Context) error {
					time.Sleep(20 * time.Millisecond)
					return nil
				})
			})
		})
		for _, err := range errs {
			require.NoError(t, err)
		}
	})

	t.Run("opposite orders: the descending one is rejected, no deadlock", func(t *testing.T) {
		// Both transactions hold their first lock before either asks for the second (a
		// barrier, not a sleep). Without the guard this is the classic A->B / B->A deadlock.
		bar := newBarrier(ctx, 2)
		errs := runConcurrently(2, func(i int) error {
			first, second := lo, hi
			if i == 1 {
				first, second = hi, lo
			}
			return repo.WithCartLock(ctx, first, func(outer context.Context) error {
				if err := bar.await(ctx); err != nil {
					return err
				}
				return repo.WithCartLock(outer, second, func(context.Context) error { return nil })
			})
		})
		for _, err := range errs {
			if err != nil {
				assert.NotContains(t, err.Error(), "40P01", "must not deadlock")
			}
		}
		require.NoError(t, errs[0])
		require.ErrorIs(t, errs[1], repository.ErrLockOrder)
	})

	t.Run("a sibling after a returned nested call still sees its lock", func(t *testing.T) {
		// Locks live until the transaction ends, so lo, then hi (returned), then mid must be
		// rejected: the session still holds hi.
		mid := lo + "m" // lo < mid < hi: hi cannot have lo as a prefix (equal length, lo != hi)
		err := repo.WithCartLock(ctx, lo, func(outer context.Context) error {
			require.NoError(t, repo.WithCartLock(outer, hi, func(context.Context) error { return nil }))
			return repo.WithCartLock(outer, mid, func(context.Context) error {
				t.Fatal("callback must not run for an out-of-order sibling lock")
				return nil
			})
		})
		require.ErrorIs(t, err, repository.ErrLockOrder)
	})

	t.Run("a ctx captured from a finished transaction cannot join it", func(t *testing.T) {
		var captured context.Context
		require.NoError(t, repo.WithCartLock(ctx, lo, func(txCtx context.Context) error {
			captured = txCtx
			return nil
		}))
		ran := false
		err := repo.WithCartLock(captured, hi, func(context.Context) error {
			ran = true
			return nil
		})
		require.ErrorIs(t, err, repository.ErrStaleCartTx)
		assert.True(t, rabbitmq.IsPermanent(err))
		assert.False(t, ran, "the callback must not run on a dead transaction")

		// Also after a rollback, and for a cart the dead transaction already held.
		captured = nil
		_ = repo.WithCartLock(ctx, lo, func(txCtx context.Context) error {
			captured = txCtx
			return errors.New("boom")
		})
		err = repo.WithCartLock(captured, lo, func(context.Context) error { return nil })
		require.ErrorIs(t, err, repository.ErrStaleCartTx)

		// A fresh ctx is unaffected.
		require.NoError(t, repo.WithCartLock(ctx, hi, func(context.Context) error { return nil }))
	})

	t.Run("separate transactions do not share the held set", func(t *testing.T) {
		require.NoError(t, repo.WithCartLock(ctx, hi, func(context.Context) error { return nil }))
		// hi was held by the previous transaction only; lo is fine in a new one.
		require.NoError(t, repo.WithCartLock(ctx, lo, func(context.Context) error { return nil }))
	})
}

// A nested WithCartLock joins the outer transaction (same cart or another) instead of opening
// a second one, which would wait on the lock the outer call holds. The timeout turns that
// self-deadlock into a failure.
func TestWithCartLock_Reentrant(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	cartA, cartB := orderedCartIDs()

	t.Run("nested call for the same cart joins the transaction", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := repo.WithCartLock(ctx, cartA, func(outer context.Context) error {
			return repo.WithCartLock(outer, cartA, func(inner context.Context) error {
				return repo.Save(inner, &domain.Cart{ID: cartA, Status: domain.CartStatusActive,
					Version: 1, ValidForEnd: time.Now().UTC().Add(time.Hour)}, nil)
			})
		})
		require.NoError(t, err)
		cart, err := repo.Get(context.Background(), cartA)
		require.NoError(t, err)
		assert.NotNil(t, cart, "the nested save commits with the outer transaction")
	})

	t.Run("nested call for another cart joins and its writes roll back with the outer", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		boom := errors.New("boom")
		err := repo.WithCartLock(ctx, cartA, func(outer context.Context) error {
			require.NoError(t, repo.WithCartLock(outer, cartB, func(inner context.Context) error {
				return repo.Save(inner, &domain.Cart{ID: cartB, Status: domain.CartStatusActive,
					Version: 1, ValidForEnd: time.Now().UTC().Add(time.Hour)}, nil)
			}))
			return boom
		})
		require.ErrorIs(t, err, boom)
		cart, err := repo.Get(context.Background(), cartB)
		require.NoError(t, err)
		assert.Nil(t, cart, "the nested write belongs to the outer transaction")
	})

	t.Run("nested lock failure is returned", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		db2 := setupDB(t)
		repo2 := repository.NewCartRepository(db2)
		err := repo2.WithCartLock(ctx, cartA, func(outer context.Context) error {
			failWhen(t, db2, "raw", "pg_advisory_xact_lock")
			return repo2.WithCartLock(outer, cartB, func(context.Context) error {
				t.Fatal("callback must not run without the lock")
				return nil
			})
		})
		require.ErrorIs(t, err, errInjected)
	})
}

// A nested WithCartLock must really take its own cart's lock: while another connection holds
// cart B's lock, the nested call for B blocks until it is released.
func TestWithCartLock_NestedBlocksOnHeldLock(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	cartA, cartB := orderedCartIDs()

	held := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- repo.WithCartLock(context.Background(), cartB, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	released := false
	releaseB := func() {
		if !released {
			released = true
			close(release)
		}
	}
	defer func() {
		releaseB()
		require.NoError(t, <-holderDone)
	}()
	select {
	case <-held:
	case err := <-holderDone:
		t.Fatalf("holder ended before holding the lock: %v", err)
	}

	nest := func(ctx context.Context, ran *bool) error {
		return repo.WithCartLock(ctx, cartA, func(outer context.Context) error {
			return repo.WithCartLock(outer, cartB, func(context.Context) error {
				*ran = true
				return nil
			})
		})
	}

	// While B is held the nested call cannot get past the lock: the context deadline ends it.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var ranBlocked bool
	err := nest(ctx, &ranBlocked)
	require.Error(t, err, "the nested call must wait for cart B's lock")
	assert.False(t, ranBlocked, "the nested callback must not run while B is locked elsewhere")

	// Once B is released the same nesting succeeds.
	releaseB()
	require.NoError(t, <-holderDone)
	holderDone <- nil
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	var ran bool
	require.NoError(t, nest(ctx2, &ran))
	assert.True(t, ran)
}
