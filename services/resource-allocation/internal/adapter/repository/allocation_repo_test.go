package repository_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/resource-allocation/internal/adapter/repository"
	"tmf/services/resource-allocation/internal/core/domain"
)

func TestSeed_CatalogAndPools(t *testing.T) {
	repo := repository.NewRepo(newDB(t))
	ctx := context.Background()

	specs, err := repo.ListSpecifications(ctx)
	require.NoError(t, err)
	require.Len(t, specs, 3)
	assert.Equal(t, domain.Specification{ID: "RS_ONT", Name: "Optical network terminal", Type: "ont", Description: "An ONT of the stock, by serial number"}, specs[0])
	assert.Equal(t, "RS_PORT", specs[1].ID)
	assert.Equal(t, "RS_VLAN", specs[2].ID)

	one, err := repo.GetSpecification(ctx, "RS_VLAN")
	require.NoError(t, err)
	assert.Equal(t, "vlan", one.Type)
	_, err = repo.GetSpecification(ctx, "RS_NOPE")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	pools, err := repo.ListPools(ctx)
	require.NoError(t, err)
	require.Len(t, pools, 3)
	for _, p := range pools {
		assert.Equal(t, 8, p.Total, p.SpecificationID)
		assert.Zero(t, p.Allocated)
		assert.Equal(t, 8, p.Available())
	}
	pool, err := repo.GetPool(ctx, "RS_PORT")
	require.NoError(t, err)
	assert.Equal(t, domain.Pool{SpecificationID: "RS_PORT", Name: "OLT access port", Type: "port", Total: 8}, pool)
	_, err = repo.GetPool(ctx, "RS_NOPE")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestReads_FailWhenTheDatabaseFails(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		kind, table string
		call        func(*repository.Repo) error
	}{
		"list specifications": {"query", "resource_specifications", func(r *repository.Repo) error { _, err := r.ListSpecifications(ctx); return err }},
		"get specification":   {"query", "resource_specifications", func(r *repository.Repo) error { _, err := r.GetSpecification(ctx, "RS_PORT"); return err }},
		"list pools":          {"raw", "pool_items", func(r *repository.Repo) error { _, err := r.ListPools(ctx); return err }},
		"get pool":            {"raw", "pool_items", func(r *repository.Repo) error { _, err := r.GetPool(ctx, "RS_PORT"); return err }},
		"find order": {"query", "resource_orders", func(r *repository.Repo) error {
			_, err := r.FindOrder(ctx, domain.OrderRef{ID: "x"}, false)
			return err
		}},
		"list orders count": {"count", "resource_orders", func(r *repository.Repo) error {
			_, _, err := r.ListOrders(ctx, domain.OrderFilter{Limit: 1})
			return err
		}},
		"list orders": {"query", "resource_orders", func(r *repository.Repo) error {
			_, _, err := r.ListOrders(ctx, domain.OrderFilter{Limit: 1})
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			db := newDB(t)
			boom := failOn(db, tc.kind, tc.table)
			assert.ErrorIs(t, tc.call(repository.NewRepo(db)), boom)
		})
	}
}

func TestCreateOrder_StoresOnceAndReturnsTheStoredOrderForARepeat(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	o := order("rfs-1", "RS_PORT", "RS_VLAN")

	require.NoError(t, run(t, db, func(ctx context.Context) error {
		stored, inserted, err := repo.CreateOrder(ctx, o)
		assert.True(t, inserted)
		assert.Equal(t, o, stored)
		return err
	}))

	again := order("rfs-1", "RS_ONT")
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		stored, inserted, err := repo.CreateOrder(ctx, again)
		assert.False(t, inserted, "the external id has an order")
		assert.Equal(t, o.ID, stored.ID)
		require.Len(t, stored.Items, 2, "the stored order, not the repeated request")
		assert.Equal(t, "RS_PORT", stored.Items[0].SpecificationID)
		assert.Equal(t, "2", stored.Items[1].ID)
		return err
	}))
	var n int64
	require.NoError(t, db.Table("resource_orders").Count(&n).Error)
	assert.EqualValues(t, 1, n)
}

func TestCreateOrder_Errors(t *testing.T) {
	t.Run("outside a transaction", func(t *testing.T) {
		repo := repository.NewRepo(newDB(t))
		_, _, err := repo.CreateOrder(context.Background(), order("x", "RS_PORT"))
		assert.ErrorIs(t, err, repository.ErrNoTransaction)
	})
	for name, tc := range map[string]struct{ kind, table string }{
		"the order insert": {"create", "resource_orders"},
		"the item insert":  {"create", "resource_order_items"},
	} {
		t.Run(name, func(t *testing.T) {
			db := newDB(t)
			boom := failOn(db, tc.kind, tc.table)
			err := run(t, db, func(ctx context.Context) error {
				_, _, err := repository.NewRepo(db).CreateOrder(ctx, order("x", "RS_PORT"))
				return err
			})
			assert.ErrorIs(t, err, boom)
		})
	}
	t.Run("reading back the stored order of a repeat", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		mustAllocate(t, db, repo, order("x", "RS_PORT"))
		boom := failOn(db, "query", "resource_orders")
		err := run(t, db, func(ctx context.Context) error {
			_, _, err := repo.CreateOrder(ctx, order("x", "RS_PORT"))
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
}

func TestAllocate_HandsOutTheOldestFreeResourceAndRefusesWhenEmpty(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)

	var values []string
	for i := 0; i < 8; i++ {
		o := mustAllocate(t, db, repo, order(fmt.Sprint("rfs-", i), "RS_PORT", "RS_VLAN"))
		values = append(values, o.Items[0].Resource.Value+"/"+o.Items[1].Resource.Value)
	}
	assert.Equal(t, []string{
		"OLT-01/1/1/100", "OLT-01/1/2/101", "OLT-01/1/3/102", "OLT-01/1/4/103",
		"OLT-01/1/5/104", "OLT-01/1/6/105", "OLT-01/1/7/106", "OLT-01/1/8/107",
	}, values)

	pool, err := repo.GetPool(context.Background(), "RS_PORT")
	require.NoError(t, err)
	assert.Equal(t, 8, pool.Allocated)
	ont, err := repo.GetPool(context.Background(), "RS_ONT")
	require.NoError(t, err)
	assert.Zero(t, ont.Allocated, "another pool is untouched")

	o := order("rfs-9", "RS_PORT")
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, _, err := repo.CreateOrder(ctx, o)
		require.NoError(t, err)
		_, err = repo.Allocate(ctx, o.Items[0].UID, "RS_PORT", t0)
		assert.ErrorIs(t, err, domain.ErrPoolExhausted)
		return nil
	}))
}

func TestAllocate_Errors(t *testing.T) {
	t.Run("outside a transaction", func(t *testing.T) {
		_, err := repository.NewRepo(newDB(t)).Allocate(context.Background(), "7c9e6679-7425-40de-944b-e07fc1f90ae7", "RS_PORT", t0)
		assert.ErrorIs(t, err, repository.ErrNoTransaction)
	})
	t.Run("the pool update", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "raw", "UPDATE pool_items")
		err := run(t, db, func(ctx context.Context) error {
			_, err := repository.NewRepo(db).Allocate(ctx, "7c9e6679-7425-40de-944b-e07fc1f90ae7", "RS_PORT", t0)
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("the lookup of what the item holds", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "raw", "WHERE allocated_item_id = ")
		err := run(t, db, func(ctx context.Context) error {
			_, err := repository.NewRepo(db).Allocate(ctx, "7c9e6679-7425-40de-944b-e07fc1f90ae7", "RS_PORT", t0)
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("the item update", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		o := order("x", "RS_PORT")
		boom := failOn(db, "update", "resource_order_items")
		err := run(t, db, func(ctx context.Context) error {
			if _, _, err := repo.CreateOrder(ctx, o); err != nil {
				return err
			}
			_, err := repo.Allocate(ctx, o.Items[0].UID, "RS_PORT", t0)
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
}

func TestFindOrder_ByIDAndExternalIDWithTheAllocations(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	o := mustAllocate(t, db, repo, order("rfs-1", "RS_PORT", "RS_ONT"))
	ctx := context.Background()

	byID, err := repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, false)
	require.NoError(t, err)
	assert.Equal(t, o, byID)
	byExternal, err := repo.FindOrder(ctx, domain.OrderRef{ExternalID: "rfs-1"}, false)
	require.NoError(t, err)
	assert.Equal(t, o, byExternal)

	require.NoError(t, run(t, db, func(ctx context.Context) error {
		locked, err := repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, true)
		assert.Equal(t, o.ID, locked.ID)
		return err
	}))

	_, err = repo.FindOrder(ctx, domain.OrderRef{ExternalID: "nobody"}, false)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = repo.FindOrder(ctx, domain.OrderRef{ID: "7c9e6679-7425-40de-944b-e07fc1f90ae7"}, false)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestFindOrder_FailsWhenTheItemsCannotBeRead(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	o := mustAllocate(t, db, repo, order("rfs-1", "RS_PORT"))
	boom := failOn(db, "raw", "resource_order_items")

	_, err := repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)
	assert.ErrorIs(t, err, boom)
	_, _, err = repo.ListOrders(context.Background(), domain.OrderFilter{Limit: 10})
	assert.ErrorIs(t, err, boom)
}

func TestCancellation_FreesTheResourcesAndKeepsTheHistory(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	keep := mustAllocate(t, db, repo, order("keep", "RS_PORT"))
	o := mustAllocate(t, db, repo, order("rfs-1", "RS_PORT", "RS_VLAN"))
	released := o.Cancel("customer cancelled", t0)

	mustRelease(t, db, repo, o, released)

	got, err := repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)
	require.NoError(t, err)
	assert.Equal(t, o, got, "cancelled order, items cancelled, the allocations kept on the items")
	port, err := repo.GetPool(context.Background(), "RS_PORT")
	require.NoError(t, err)
	assert.Equal(t, 1, port.Allocated, "only the other order still holds a port")
	vlan, err := repo.GetPool(context.Background(), "RS_VLAN")
	require.NoError(t, err)
	assert.Zero(t, vlan.Allocated)
	other, err := repo.FindOrder(context.Background(), domain.OrderRef{ID: keep.ID}, false)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, other.State)

	// The freed resources are the first handed out again.
	again := mustAllocate(t, db, repo, order("rfs-2", "RS_PORT", "RS_VLAN"))
	assert.Equal(t, o.Items[0].Resource, again.Items[0].Resource)
	assert.Equal(t, o.Items[1].Resource, again.Items[1].Resource)
}

func TestRelease_OfOneItemFreesOnlyItsResource(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	o := mustAllocate(t, db, repo, order("rfs-1", "RS_PORT", "RS_VLAN", "RS_ONT"))
	released := o.Release([]string{o.Items[1].ID}, "vlan changed", t0.Add(time.Minute))
	require.Len(t, released, 1)

	mustRelease(t, db, repo, o, released)

	got, err := repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)
	require.NoError(t, err)
	assert.Equal(t, o, got, "order completed, the VLAN item cancelled with its date and reason, the allocation kept")
	assert.Equal(t, domain.StateCompleted, got.State)
	assert.Equal(t, "vlan changed", got.Items[1].CancellationReason)
	for spec, held := range map[string]int{"RS_PORT": 1, "RS_VLAN": 0, "RS_ONT": 1} {
		pool, err := repo.GetPool(context.Background(), spec)
		require.NoError(t, err)
		assert.Equal(t, held, pool.Allocated, spec)
	}
	// The VLAN is the next one out; the other two items still hold theirs.
	again := mustAllocate(t, db, repo, order("rfs-2", "RS_VLAN"))
	assert.Equal(t, o.Items[1].Resource, again.Items[0].Resource)
}

// The database refuses to store the release of an item that does not hold its resource any more:
// a second release (which the order's row lock normally prevents) cannot count twice.
func TestStoreRelease_RefusesAnItemThatIsNotCompleted(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	o := mustAllocate(t, db, repo, order("rfs-1", "RS_PORT", "RS_VLAN"))
	released := o.Release([]string{o.Items[0].ID}, "", t0)
	mustRelease(t, db, repo, o, released)

	err := run(t, db, func(ctx context.Context) error { return repo.StoreRelease(ctx, o, released) })

	assert.ErrorIs(t, err, domain.ErrConflict)
	got, err := repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)
	require.NoError(t, err)
	assert.Equal(t, o, got, "the refused release changed nothing")
}

func TestStoreRelease_Errors(t *testing.T) {
	t.Run("outside a transaction", func(t *testing.T) {
		assert.ErrorIs(t, repository.NewRepo(newDB(t)).StoreRelease(context.Background(), order("x", "RS_PORT"), nil), repository.ErrNoTransaction)
	})
	for _, table := range []string{"resource_order_items", "resource_orders"} {
		t.Run(table, func(t *testing.T) {
			db := newDB(t)
			repo := repository.NewRepo(db)
			o := mustAllocate(t, db, repo, order("x", "RS_PORT"))
			released := o.Cancel("", t0)
			boom := failOn(db, "update", table)
			assert.ErrorIs(t, run(t, db, func(ctx context.Context) error { return repo.StoreRelease(ctx, o, released) }), boom)
		})
	}
}

func TestReleaseResources(t *testing.T) {
	t.Run("frees what the items hold and nothing else, and repeats", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		keep := mustAllocate(t, db, repo, order("keep", "RS_PORT"))
		o := mustAllocate(t, db, repo, order("rfs-1", "RS_PORT", "RS_VLAN"))
		uids := []string{o.Items[0].UID, o.Items[1].UID, "7c9e6679-7425-40de-944b-e07fc1f90ae7"}

		for range 2 {
			require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.ReleaseResources(ctx, uids) }))
		}

		port, err := repo.GetPool(context.Background(), "RS_PORT")
		require.NoError(t, err)
		assert.Equal(t, 1, port.Allocated, "the other order keeps its port")
		vlan, err := repo.GetPool(context.Background(), "RS_VLAN")
		require.NoError(t, err)
		assert.Zero(t, vlan.Allocated)
		got, err := repo.FindOrder(context.Background(), domain.OrderRef{ID: keep.ID}, false)
		require.NoError(t, err)
		assert.Equal(t, keep, got)
		var linked int64
		require.NoError(t, db.Table("resource_order_items").Where("pool_item_id IS NOT NULL AND id IN ?", uids).Count(&linked).Error)
		assert.Zero(t, linked, "the items no longer name the resources they held")
	})
	t.Run("no key is no statement", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		boom := failOn(db, "update", "pool_items")
		require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.ReleaseResources(ctx, nil) }))
		assert.Error(t, boom)
	})
	t.Run("outside a transaction", func(t *testing.T) {
		assert.ErrorIs(t, repository.NewRepo(newDB(t)).ReleaseResources(context.Background(), []string{"x"}), repository.ErrNoTransaction)
	})
	for _, table := range []string{"pool_items", "resource_order_items"} {
		t.Run("the update of "+table+" fails", func(t *testing.T) {
			db := newDB(t)
			repo := repository.NewRepo(db)
			boom := failOn(db, "update", table)
			assert.ErrorIs(t, run(t, db, func(ctx context.Context) error {
				return repo.ReleaseResources(ctx, []string{"7c9e6679-7425-40de-944b-e07fc1f90ae7"})
			}), boom)
		})
	}
}

func TestSaveAllocation(t *testing.T) {
	t.Run("the order shows what the inventory reserved, whatever the stand-in's pool holds", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		o := order("rfs-1", "RS_PORT")
		require.NoError(t, run(t, db, func(ctx context.Context) error {
			if _, _, err := repo.CreateOrder(ctx, o); err != nil {
				return err
			}
			return repo.SaveAllocation(ctx, o.Items[0].UID, domain.Allocation{ID: "oss-4711", Value: "OLT-77/3/9"})
		}))

		got, err := repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)
		require.NoError(t, err)
		assert.Equal(t, &domain.Allocation{ID: "oss-4711", Value: "OLT-77/3/9"}, got.Items[0].Resource)
		var n int64
		require.NoError(t, db.Table("pool_items").Where("allocated_item_id IS NOT NULL").Count(&n).Error)
		assert.Zero(t, n, "no stand-in pool resource is involved")
	})
	t.Run("outside a transaction", func(t *testing.T) {
		assert.ErrorIs(t, repository.NewRepo(newDB(t)).SaveAllocation(context.Background(), "x", domain.Allocation{}), repository.ErrNoTransaction)
	})
	t.Run("the update fails", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		boom := failOn(db, "update", "resource_order_items")
		assert.ErrorIs(t, run(t, db, func(ctx context.Context) error {
			return repo.SaveAllocation(ctx, "x", domain.Allocation{ID: "a", Value: "b"})
		}), boom)
	})
}

func TestListOrders_FiltersAndPages(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()

	empty, total, err := repo.ListOrders(ctx, domain.OrderFilter{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, empty)
	assert.NotNil(t, empty)
	assert.Zero(t, total)

	a := mustAllocate(t, db, repo, order("a", "RS_PORT"))
	b := mustAllocate(t, db, repo, order("b", "RS_VLAN", "RS_ONT"))
	released := b.Cancel("", t0)
	mustRelease(t, db, repo, b, released)

	all, total, err := repo.ListOrders(ctx, domain.OrderFilter{Limit: 10})
	require.NoError(t, err)
	assert.EqualValues(t, 2, total)
	assert.Len(t, all, 2)

	cancelled, total, err := repo.ListOrders(ctx, domain.OrderFilter{State: "cancelled", Limit: 10})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, cancelled, 1)
	assert.Equal(t, b, cancelled[0])

	byExternal, _, err := repo.ListOrders(ctx, domain.OrderFilter{ExternalID: "a", Limit: 10})
	require.NoError(t, err)
	require.Len(t, byExternal, 1)
	assert.Equal(t, a, byExternal[0])

	page, total, err := repo.ListOrders(ctx, domain.OrderFilter{Offset: 1, Limit: 1})
	require.NoError(t, err)
	assert.EqualValues(t, 2, total, "the total ignores the page")
	assert.Len(t, page, 1)
}

// The database itself refuses a double allocation, whatever the code does.
func TestConstraints_RefuseADoubleAllocation(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	first := mustAllocate(t, db, repo, order("first", "RS_PORT"))
	second := mustAllocate(t, db, repo, order("second", "RS_PORT"))
	poolItem := first.Items[0].Resource.ID

	// Another item cannot name a pool resource a live item already holds.
	err := db.Exec("UPDATE resource_order_items SET pool_item_id = ? WHERE id = ?", poolItem, second.Items[0].UID).Error
	assert.ErrorContains(t, err, "resource_order_items_live_pool_item_key")

	// A pool resource cannot be handed to a second item, and an item holds one resource.
	err = db.Exec("UPDATE pool_items SET allocated_item_id = ?, allocated_at = now() WHERE id = ?", first.Items[0].UID, second.Items[0].Resource.ID).Error
	assert.ErrorContains(t, err, "pool_items_allocated_item_key")

	// A free resource carries no allocation time, a held one has one.
	err = db.Exec("UPDATE pool_items SET allocated_at = NULL WHERE id = ?", poolItem).Error
	assert.ErrorContains(t, err, "pool_items_allocation_check")

	// A cancelled item no longer counts as live: its resource can be held again.
	require.NoError(t, db.Exec("UPDATE resource_order_items SET state = 'cancelled', cancelled_at = now() WHERE id = ?", first.Items[0].UID).Error)
	require.NoError(t, db.Exec("UPDATE resource_order_items SET pool_item_id = ? WHERE id = ?", poolItem, second.Items[0].UID).Error)
}

// Concurrent allocations in separate transactions never get the same resource, and none is lost.
func TestAllocate_ConcurrentTransactionsNeverShareAResource(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	const racers = 24 // three times the pool: eight win, sixteen find it empty
	type result struct {
		value string
		err   error
	}
	results := make(chan result, racers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		o := order(fmt.Sprint("race-", i), "RS_ONT")
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			var got string
			err := repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
				if _, _, err := repo.CreateOrder(ctx, o); err != nil {
					return err
				}
				a, err := repo.Allocate(ctx, o.Items[0].UID, "RS_ONT", t0)
				got = a.Value
				return err
			})
			results <- result{got, err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	won, empty := map[string]int{}, 0
	for r := range results {
		switch r.err {
		case nil:
			won[r.value]++
		default:
			require.ErrorIs(t, r.err, domain.ErrPoolExhausted)
			empty++
		}
	}
	assert.Len(t, won, 8, "every resource was handed out")
	for v, n := range won {
		assert.Equal(t, 1, n, "%s was allocated %d times", v, n)
	}
	assert.Equal(t, racers-8, empty)
}

// takeAll allocates ONTs until only left remain free.
func takeAll(t *testing.T, db *gorm.DB, repo *repository.Repo, left int) {
	t.Helper()
	for i := 0; i < 8-left; i++ {
		mustAllocate(t, db, repo, order(fmt.Sprint("fill-", i), "RS_ONT"))
	}
}

// holdOne starts a transaction that allocates an ONT for an order of its own and holds it until
// release is closed, then rolls back.
func holdOne(t *testing.T, db *gorm.DB, repo *repository.Repo, external string) (release func(), done <-chan error) {
	t.Helper()
	o := order(external, "RS_ONT")
	holding, end, result := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		result <- repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
			if _, _, err := repo.CreateOrder(ctx, o); err != nil {
				return err
			}
			if _, err := repo.Allocate(ctx, o.Items[0].UID, "RS_ONT", t0); err != nil {
				return err
			}
			close(holding)
			<-end
			return errors.New("rolled back")
		})
	}()
	<-holding
	return func() { close(end) }, result
}

func allocateOnce(db *gorm.DB, repo *repository.Repo, external string) error {
	return allocateReporting(db, repo, external, nil)
}

// allocateReporting is allocateOnce that first sends its backend's pid on pids (when not nil), for
// waitUntilBlocked.
func allocateReporting(db *gorm.DB, repo *repository.Repo, external string, pids chan<- int64) error {
	o := order(external, "RS_ONT")
	return repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		if pids != nil {
			if err := reportPID(ctx, pids); err != nil {
				return err
			}
		}
		if _, _, err := repo.CreateOrder(ctx, o); err != nil {
			return err
		}
		_, err := repo.Allocate(ctx, o.Items[0].UID, "RS_ONT", t0)
		return err
	})
}

// The last free resource is locked by a transaction that rolls back: the allocation waits and gets it.
func TestAllocate_WaitsForAContenderThatRollsBackAndTakesItsResource(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1)
	release, held := holdOne(t, db, repo, "holder")

	result := make(chan error, 1)
	go func() { result <- allocateOnce(db, repo, "waiter") }()
	select {
	case err := <-result:
		t.Fatalf("the allocation must wait for the holder, got %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	require.Error(t, <-held)
	require.NoError(t, <-result)
}

// The contender commits instead: the pool is empty after the wait, and only then is it exhausted.
func TestAllocate_IsExhaustedOnceTheWaitedForContenderCommits(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1)
	o := order("holder", "RS_ONT")
	holding, end, held := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		held <- repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
			if _, _, err := repo.CreateOrder(ctx, o); err != nil {
				return err
			}
			_, err := repo.Allocate(ctx, o.Items[0].UID, "RS_ONT", t0)
			close(holding)
			<-end
			return err
		})
	}()
	<-holding
	result := make(chan error, 1)
	go func() { result <- allocateOnce(db, repo, "waiter") }()
	time.Sleep(300 * time.Millisecond)
	close(end)
	require.NoError(t, <-held)
	assert.ErrorIs(t, <-result, domain.ErrPoolExhausted)
}

func TestAllocate_AWaitThatTimesOutIsContendedNotExhausted(t *testing.T) {
	defer repository.SetContentionTimeout(200 * time.Millisecond)()
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1)
	release, held := holdOne(t, db, repo, "holder")
	defer func() { release(); assert.Error(t, <-held) }()

	err := allocateOnce(db, repo, "waiter")

	require.ErrorIs(t, err, domain.ErrAllocationContended)
	assert.NotErrorIs(t, err, domain.ErrPoolExhausted)
}

func TestAllocate_GivesUpAfterTheRoundsAreSpent(t *testing.T) {
	defer repository.SetMaxRounds(1)()
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1)
	release, held := holdOne(t, db, repo, "holder")

	result := make(chan error, 1)
	go func() { result <- allocateOnce(db, repo, "waiter") }()
	time.Sleep(300 * time.Millisecond)
	release()
	require.Error(t, <-held)

	err := <-result
	require.ErrorIs(t, err, domain.ErrAllocationContended)
	assert.ErrorContains(t, err, "kept changing")
}

// Two multi-item allocations that each hold one of the last two resources and wait for the other's:
// the database picks one as the deadlock victim (ErrAllocationContended), the other completes.
func TestAllocate_ADeadlockedWaitIsContendedForTheVictim(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 2)

	var first, wg sync.WaitGroup
	first.Add(2)
	errs := make(chan error, 2)
	for _, ext := range []string{"a", "b"} {
		o := order(ext, "RS_ONT", "RS_ONT")
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
				if _, _, err := repo.CreateOrder(ctx, o); err != nil {
					return err
				}
				if _, err := repo.Allocate(ctx, o.Items[0].UID, "RS_ONT", t0); err != nil {
					return err
				}
				first.Done()
				first.Wait()
				_, err := repo.Allocate(ctx, o.Items[1].UID, "RS_ONT", t0)
				return err
			})
		}()
	}
	wg.Wait()
	close(errs)

	var victims, winners int
	for err := range errs {
		switch {
		case err == nil:
			winners++
		case errors.Is(err, domain.ErrAllocationContended):
			victims++
		default:
			t.Errorf("unexpected error %v", err)
		}
	}
	assert.Equal(t, 1, victims, "the database chose one victim")
	assert.Equal(t, 1, winners, "the other took the victim's freed resource")
}

func TestAllocate_WaitErrors(t *testing.T) {
	for name, tc := range map[string]func(sql string) bool{
		"the count of free-looking resources": func(sql string) bool { return strings.Contains(sql, "SELECT count(*)") },
		"setting the wait bound":              func(sql string) bool { return strings.Contains(sql, "lock_timeout") },
		"opening the round's savepoint":       func(sql string) bool { return strings.HasPrefix(sql, "SAVEPOINT") },
		"the wait itself": func(sql string) bool {
			return strings.Contains(sql, "FOR UPDATE") && !strings.Contains(sql, "SKIP LOCKED")
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := newDB(t)
			repo := repository.NewRepo(db)
			takeAll(t, db, repo, 1)
			release, held := holdOne(t, db, repo, "holder")
			defer func() { release(); assert.Error(t, <-held) }()
			boom := failOnSQL(db, tc)
			err := allocateOnce(db, repo, "waiter")
			assert.ErrorIs(t, err, boom)
			assert.NotErrorIs(t, err, domain.ErrAllocationContended)
		})
	}
}

// A failure to roll a waiting round back to its savepoint is returned as it is, whether it is the
// rollback before the wait (1) or the one when the wait has ended (2).
func TestAllocate_RollingTheRoundBackFailureIsReturned(t *testing.T) {
	for _, failing := range []int{1, 2} {
		t.Run(fmt.Sprint("rollback ", failing), func(t *testing.T) {
			db := newDB(t)
			repo := repository.NewRepo(db)
			takeAll(t, db, repo, 1)
			release, held := holdOne(t, db, repo, "holder")
			calls := 0
			boom := failOnSQL(db, func(sql string) bool {
				if strings.HasPrefix(sql, "ROLLBACK TO SAVEPOINT") {
					calls++
					return calls == failing
				}
				return false
			})
			go func() { time.Sleep(300 * time.Millisecond); release() }()

			err := allocateOnce(db, repo, "waiter")

			assert.ErrorIs(t, err, boom)
			assert.Error(t, <-held)
		})
	}
}

// A failure to release the savepoint of the round that took a resource is returned as it is.
func TestAllocate_ReleasingTheRoundSavepointFailureIsReturned(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	boom := failOnSQL(db, func(sql string) bool { return strings.HasPrefix(sql, "RELEASE SAVEPOINT") })

	assert.ErrorIs(t, allocateOnce(db, repo, "free"), boom)
}

func showLockTimeout(t *testing.T, tx *gorm.DB) string {
	t.Helper()
	var v string
	require.NoError(t, tx.Raw("SHOW lock_timeout").Scan(&v).Error)
	return v
}

// The wait is bound by lock_timeout only while it lasts: the rest of the transaction (the next
// items, the outbox insert) runs under the setting it had before.
func TestAllocate_LockTimeoutIsPutBackAfterTheWait(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1)
	release, held := holdOne(t, db, repo, "holder")
	o := order("waiter", "RS_ONT")

	var before, after string
	result := make(chan error, 1)
	go func() {
		result <- repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
			before = showLockTimeout(t, repository.GetTx(ctx, db))
			if _, _, err := repo.CreateOrder(ctx, o); err != nil {
				return err
			}
			_, err := repo.Allocate(ctx, o.Items[0].UID, "RS_ONT", t0)
			after = showLockTimeout(t, repository.GetTx(ctx, db))
			return err
		})
	}()
	time.Sleep(300 * time.Millisecond)
	release()
	require.Error(t, <-held)
	require.NoError(t, <-result)

	assert.Equal(t, before, after)
}

// lock_timeout is transaction-local: the pooled connection comes back unchanged after a
// transaction that waited, whether it committed or rolled back.
func TestAllocate_LockTimeoutDoesNotLeakToThePooledConnection(t *testing.T) {
	// setup leaves one free resource held by a rolling back transaction; one connection is the
	// holder's, the waiter and the check share the other.
	setup := func(t *testing.T) (*gorm.DB, *repository.Repo, func(), <-chan error, string) {
		db := newDB(t)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		sqlDB.SetMaxOpenConns(2)
		repo := repository.NewRepo(db)
		takeAll(t, db, repo, 1)
		baseline := showLockTimeout(t, db)
		release, held := holdOne(t, db, repo, "holder")
		return db, repo, release, held, baseline
	}

	t.Run("committed after the wait", func(t *testing.T) {
		db, repo, release, held, baseline := setup(t)
		result := make(chan error, 1)
		go func() { result <- allocateOnce(db, repo, "waiter") }()
		time.Sleep(300 * time.Millisecond)
		release()
		require.Error(t, <-held)
		require.NoError(t, <-result)
		assert.Equal(t, baseline, showLockTimeout(t, db))
	})

	t.Run("rolled back after the wait timed out", func(t *testing.T) {
		defer repository.SetContentionTimeout(200 * time.Millisecond)()
		db, repo, release, held, baseline := setup(t)
		require.ErrorIs(t, allocateOnce(db, repo, "waiter"), domain.ErrAllocationContended)
		assert.Equal(t, baseline, showLockTimeout(t, db))
		release()
		require.Error(t, <-held)
	})
}

// The wait never outlives the caller's deadline.
func TestAllocate_AWaitEndsWithTheDeadlineOfTheContext(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1)
	release, held := holdOne(t, db, repo, "holder")
	defer func() { release(); assert.Error(t, <-held) }()
	o := order("waiter", "RS_ONT")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := repository.NewTransactionManager(db).Run(ctx, func(ctx context.Context) error {
		if _, _, err := repo.CreateOrder(ctx, o); err != nil {
			return err
		}
		_, err := repo.Allocate(ctx, o.Items[0].UID, "RS_ONT", t0)
		return err
	})

	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "the default wait bound is 10s")
	assert.True(t, errors.Is(err, domain.ErrAllocationContended) || errors.Is(err, context.DeadlineExceeded), err)
}

func TestWaitBound(t *testing.T) {
	assert.Equal(t, 10*time.Second, repository.WaitBound(context.Background()))

	far, cancelFar := context.WithTimeout(context.Background(), time.Hour)
	defer cancelFar()
	assert.Equal(t, 10*time.Second, repository.WaitBound(far))

	soon, cancelSoon := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelSoon()
	assert.InDelta(t, 2*time.Second, repository.WaitBound(soon), float64(time.Second))

	past, cancelPast := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelPast()
	assert.Equal(t, time.Millisecond, repository.WaitBound(past), "never 0: that would disable lock_timeout")
}

// The checkout capacity check reads the pools with ListPools while an allocation holds the last
// free resource locked: the read must not wait for it (it sees the committed state, one free ONT),
// which is why the answer to the saga never waits on a contended pool. A bounded context makes a
// lock-taking read fail the test instead of hanging it.
func TestListPools_DoesNotWaitForAContendedPool(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1)
	release, held := holdOne(t, db, repo, "holder")
	defer func() { release(); assert.Error(t, <-held) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	pools, err := repo.ListPools(ctx)

	require.NoError(t, err)
	assert.Less(t, time.Since(start), 2*time.Second, "a plain read, no lock wait")
	assert.True(t, domain.CheckCapacity(pools).Granted(), "the held ONT is still free until its holder commits")
	for _, p := range pools {
		if p.SpecificationID == "RS_ONT" {
			assert.Equal(t, 1, p.Available())
		}
	}
}

// Allocate is idempotent on the item: asking again gives the first resource and takes nothing more.
func TestAllocate_IsIdempotentPerItem(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	o := order("rfs-1", "RS_PORT")
	var first, again domain.Allocation
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		if _, _, err := repo.CreateOrder(ctx, o); err != nil {
			return err
		}
		var err error
		if first, err = repo.Allocate(ctx, o.Items[0].UID, "RS_PORT", t0); err != nil {
			return err
		}
		again, err = repo.Allocate(ctx, o.Items[0].UID, "RS_PORT", t0.Add(time.Hour))
		return err
	}))

	assert.Equal(t, first, again)
	pool, err := repo.GetPool(context.Background(), "RS_PORT")
	require.NoError(t, err)
	assert.Equal(t, 1, pool.Allocated, "one resource is held, not two")

	// The same key for another specification is a misuse, not a second reservation.
	err = run(t, db, func(ctx context.Context) error {
		_, err := repo.Allocate(ctx, o.Items[0].UID, "RS_VLAN", t0)
		return err
	})
	require.ErrorIs(t, err, domain.ErrInvalidRequest)
	assert.ErrorContains(t, err, "already holds a resource of RS_PORT")
}

// holdOneEnding is holdOne whose transaction commits when commit is true.
func holdOneEnding(t *testing.T, db *gorm.DB, repo *repository.Repo, external string, commit bool) (release func(), done <-chan error) {
	t.Helper()
	o := order(external, "RS_ONT")
	holding, end, result := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		result <- repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
			if _, _, err := repo.CreateOrder(ctx, o); err != nil {
				return err
			}
			if _, err := repo.Allocate(ctx, o.Items[0].UID, "RS_ONT", t0); err != nil {
				return err
			}
			close(holding)
			<-end
			if commit {
				return nil
			}
			return errors.New("rolled back")
		})
	}()
	<-holding
	return func() { close(end) }, result
}

// Allocations that wait for contenders never deadlock with each other: every pool resource is held
// by an open transaction, waiters queue up behind them, and the holders then end (every other one
// rolls back, the rest commit). A waiter must end with a resource or pool exhausted, never with a
// deadlock (ErrAllocationContended): a wait must not keep the row locks it took while waiting.
func TestAllocate_WaitersNeverDeadlockWithEachOther(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	const holders, waiters = 8, 16
	var releases [holders]func()
	var held [holders]<-chan error
	for i := 0; i < holders; i++ {
		releases[i], held[i] = holdOneEnding(t, db, repo, fmt.Sprint("holder-", i), i%2 == 0)
	}
	results := make(chan error, waiters)
	for i := 0; i < waiters; i++ {
		go func() { results <- allocateOnce(db, repo, fmt.Sprint("waiter-", i)) }()
	}
	time.Sleep(300 * time.Millisecond) // let the waiters queue up behind the holders
	for i := 0; i < holders; i++ {
		releases[i]()
		err := <-held[i]
		assert.Equal(t, i%2 != 0, err != nil, "holder %d: %v", i, err)
	}
	var won, empty int
	for i := 0; i < waiters; i++ {
		switch err := <-results; {
		case err == nil:
			won++
		case errors.Is(err, domain.ErrPoolExhausted):
			empty++
		default:
			t.Errorf("a waiter ended with %v", err)
		}
	}
	assert.Equal(t, holders/2, won, "every resource the holders gave up was taken")
	assert.Equal(t, waiters-holders/2, empty)
}

// A round that takes nothing frees the row locks it holds before it waits: while the waiter waits
// for the holder, another connection can lock every row the waiter's statement met on the way
// (FOR UPDATE NOWAIT). The locks are put there by a hook right before the SKIP LOCKED statement,
// in the waiter's own transaction and so inside the round's savepoint; they stand for the lock of
// a row that a contender's committed allocation made unfit. The probe runs just before the wait,
// at the count of free-looking resources, where it also ends the holder, so nothing here depends
// on timing.
func TestAllocate_ARoundThatTakesNothingFreesItsRowLocksBeforeItWaits(t *testing.T) {
	db := newDB(t)
	// Each test opens its own gorm.DB, so no later test could see a leftover hook; the cleanup is
	// proved here instead: once the subtest is over, the probes are gone from the callback chain.
	t.Run("round", func(t *testing.T) { aRoundThatTakesNothingFreesItsRowLocks(t, db) })
	assert.Nil(t, db.Callback().Row().Get("probe:lock"), "the lock hook was removed")
	assert.Nil(t, db.Callback().Row().Get("probe:nowait:row"), "the probe hook was removed")
}

func aRoundThatTakesNothingFreesItsRowLocks(t *testing.T, db *gorm.DB) {
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1)
	release, held := holdOne(t, db, repo, "holder")

	const lockRows = `SELECT id FROM pool_items WHERE resource_specification_id = 'RS_ONT' AND allocated_item_id IS NOT NULL FOR UPDATE`
	var lockErr, probeErr error
	probed, locked := 0, false
	lock := func(tx *gorm.DB) {
		if !strings.HasPrefix(tx.Statement.SQL.String(), "UPDATE pool_items SET allocated_item_id") || locked {
			return
		}
		locked = true
		_, lockErr = tx.Statement.ConnPool.ExecContext(tx.Statement.Context, lockRows)
	}
	_ = db.Callback().Row().Before("gorm:row").Register("probe:lock", lock)
	nowait := func(tx *gorm.DB) {
		if !strings.Contains(tx.Statement.SQL.String(), "SELECT count(*)") {
			return
		}
		probed++
		if probed == 1 {
			probeErr = db.Exec(lockRows + " NOWAIT").Error
			release() // the holder ends only now, so the waiter is sure to have met its lock
		}
	}
	_ = db.Callback().Row().Before("gorm:row").Register("probe:nowait:row", nowait)
	t.Cleanup(func() {
		_ = db.Callback().Row().Remove("probe:lock")
		_ = db.Callback().Row().Remove("probe:nowait:row")
	})

	result := make(chan error, 1)
	go func() { result <- allocateOnce(db, repo, "waiter") }()
	require.NoError(t, <-result)
	require.Error(t, <-held)

	require.NoError(t, lockErr, "the hook locked the rows the statement met")
	require.Positive(t, probed, "the waiter reached the count of free-looking resources")
	assert.NoError(t, probeErr, "the waiter still held row locks while it waited")
}
