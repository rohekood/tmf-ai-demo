package repository_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/resource-allocation/internal/adapter/repository"
	"tmf/services/resource-allocation/internal/core/domain"
)

func addResource(t *testing.T, db *gorm.DB, spec, value string) (domain.PoolResource, error) {
	t.Helper()
	var res domain.PoolResource
	err := run(t, db, func(ctx context.Context) error {
		var err error
		res, err = repository.NewRepo(db).AddPoolResource(ctx, spec, value)
		return err
	})
	return res, err
}

func retireResource(t *testing.T, db *gorm.DB, spec, id string, at time.Time) (domain.PoolResource, error) {
	t.Helper()
	var res domain.PoolResource
	err := run(t, db, func(ctx context.Context) error {
		var err error
		res, err = repository.NewRepo(db).RetirePoolResource(ctx, spec, id, at)
		return err
	})
	return res, err
}

func TestAddPoolResource_AddsAFreeResourceAndRefusesADuplicate(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)

	res, err := addResource(t, db, "RS_PORT", "OLT-02/1/1")

	require.NoError(t, err)
	assert.True(t, domain.IsCanonicalUUID(res.ID))
	assert.Equal(t, domain.PoolResource{ID: res.ID, SpecificationID: "RS_PORT", Value: "OLT-02/1/1"}, res)
	pool, err := repo.GetPool(context.Background(), "RS_PORT")
	require.NoError(t, err)
	assert.Equal(t, 9, pool.Total)

	_, err = addResource(t, db, "RS_PORT", "OLT-02/1/1")
	require.ErrorIs(t, err, domain.ErrConflict)
	_, err = addResource(t, db, "RS_PORT", "OLT-01/1/1")
	assert.ErrorIs(t, err, domain.ErrConflict, "a seeded one too")
	_, err = addResource(t, db, "RS_VLAN", "OLT-02/1/1")
	assert.NoError(t, err, "the same value in another pool is another resource")
}

func TestAddPoolResource_IsHandedOutAfterTheOlderOnes(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	_, err := addResource(t, db, "RS_ONT", "ONT-0009")
	require.NoError(t, err)
	var values []string
	for i := 0; i < 9; i++ {
		o := mustAllocate(t, db, repo, order(fmt.Sprint("o-", i), "RS_ONT"))
		values = append(values, o.Items[0].Resource.Value)
	}
	assert.Equal(t, "ONT-0009", values[8])
}

func TestAddPoolResource_PutsARetiredResourceBackInService(t *testing.T) {
	db := newDB(t)
	first, err := addResource(t, db, "RS_PORT", "OLT-02/1/1")
	require.NoError(t, err)
	_, err = retireResource(t, db, "RS_PORT", first.ID, t0)
	require.NoError(t, err)

	again, err := addResource(t, db, "RS_PORT", "OLT-02/1/1")

	require.NoError(t, err)
	assert.Equal(t, first.ID, again.ID, "the same resource")
	assert.Nil(t, again.RetiredAt)
}

func TestRetirePoolResource_TakesAFreeResourceOutOfTheStock(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	listed, _, err := repo.ListPoolResources(context.Background(), "RS_VLAN", domain.PoolResourceFilter{Limit: 1})
	require.NoError(t, err)

	res, err := retireResource(t, db, "RS_VLAN", listed[0].ID, t0)

	require.NoError(t, err)
	assert.True(t, res.Retired())
	assert.Equal(t, t0, *res.RetiredAt)
	pool, err := repo.GetPool(context.Background(), "RS_VLAN")
	require.NoError(t, err)
	assert.Equal(t, domain.Pool{SpecificationID: "RS_VLAN", Name: "Service VLAN", Type: "vlan", Total: 7, Retired: 1}, pool)

	// Idempotent, and the first date stays.
	again, err := retireResource(t, db, "RS_VLAN", listed[0].ID, t0.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, t0, *again.RetiredAt)
}

func TestRetirePoolResource_UnknownResourceOrAnotherPool(t *testing.T) {
	db := newDB(t)
	listed, _, err := repository.NewRepo(db).ListPoolResources(context.Background(), "RS_VLAN", domain.PoolResourceFilter{Limit: 1})
	require.NoError(t, err)

	_, err = retireResource(t, db, "RS_VLAN", "7c9e6679-7425-40de-944b-e07fc1f90ae7", t0)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = retireResource(t, db, "RS_PORT", listed[0].ID, t0)
	assert.ErrorIs(t, err, domain.ErrNotFound, "the resource is in another pool")
}

// A retired resource is never handed out: the pool of eight hands out seven and then is exhausted.
func TestAllocate_NeverHandsOutARetiredResource(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	listed, _, err := repo.ListPoolResources(context.Background(), "RS_ONT", domain.PoolResourceFilter{Limit: 8})
	require.NoError(t, err)
	retired := listed[2] // ONT-0003
	_, err = retireResource(t, db, "RS_ONT", retired.ID, t0)
	require.NoError(t, err)

	var values []string
	for i := 0; i < 7; i++ {
		o := mustAllocate(t, db, repo, order(fmt.Sprint("o-", i), "RS_ONT"))
		values = append(values, o.Items[0].Resource.Value)
	}
	assert.NotContains(t, values, retired.Value)
	assert.Len(t, values, 7)

	assert.ErrorIs(t, allocateOnce(db, repo, "one-too-many"), domain.ErrPoolExhausted)
	pool, err := repo.GetPool(context.Background(), "RS_ONT")
	require.NoError(t, err)
	assert.Equal(t, 7, pool.Allocated)
	assert.Zero(t, pool.Available())
}

// A held resource can be retired: it stays with its order, and once released it is not free again.
func TestRetirePoolResource_AHeldResourceIsNotHandedOutAgainOnceReleased(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1) // seven ONTs held, ONT-0008 free
	held := mustAllocate(t, db, repo, order("holder", "RS_ONT"))
	_, err := retireResource(t, db, "RS_ONT", held.Items[0].Resource.ID, t0)
	require.NoError(t, err)
	pool, err := repo.GetPool(context.Background(), "RS_ONT")
	require.NoError(t, err)
	assert.Equal(t, domain.Pool{SpecificationID: "RS_ONT", Name: "Optical network terminal", Type: "ont", Total: 7, Allocated: 7, Retired: 1}, pool)

	held.State = domain.StateCancelled
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.Release(ctx, held) }))

	assert.ErrorIs(t, allocateOnce(db, repo, "after"), domain.ErrPoolExhausted, "the released one stays retired")
	states, _, err := repo.ListPoolResources(context.Background(), "RS_ONT", domain.PoolResourceFilter{State: domain.ResourceRetired, Limit: 10})
	require.NoError(t, err)
	require.Len(t, states, 1)
	assert.False(t, states[0].Allocated)
}

// The contention-wait path: the last free resource is locked by a transaction that retires it. The
// request that waits for it must not take it when that transaction commits.
func TestAllocate_AWaitedForResourceThatIsRetiredMeanwhileIsNotTaken(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1)
	last, _, err := repo.ListPoolResources(context.Background(), "RS_ONT", domain.PoolResourceFilter{State: domain.ResourceFree, Limit: 1})
	require.NoError(t, err)

	retiring, commit, retired := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		retired <- repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
			if _, err := repo.RetirePoolResource(ctx, "RS_ONT", last[0].ID, t0); err != nil {
				return err
			}
			close(retiring)
			<-commit
			return nil
		})
	}()
	<-retiring
	result := make(chan error, 1)
	go func() { result <- allocateOnce(db, repo, "waiter") }()
	select {
	case err := <-result:
		// Retired but uncommitted: the resource still looks free, so the allocation waits for it.
		t.Fatalf("the allocation must wait for the retiring transaction, got %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(commit)
	require.NoError(t, <-retired)

	assert.ErrorIs(t, <-result, domain.ErrPoolExhausted)
}

// The retirement rolls back: the resource is free after all and the waiting request takes it.
func TestAllocate_AWaitedForResourceWhoseRetirementRollsBackIsTaken(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1)
	last, _, err := repo.ListPoolResources(context.Background(), "RS_ONT", domain.PoolResourceFilter{State: domain.ResourceFree, Limit: 1})
	require.NoError(t, err)

	retiring, abort, retired := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		retired <- repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
			if _, err := repo.RetirePoolResource(ctx, "RS_ONT", last[0].ID, t0); err != nil {
				return err
			}
			close(retiring)
			<-abort
			return errors.New("rolled back")
		})
	}()
	<-retiring
	result := make(chan error, 1)
	go func() { result <- allocateOnce(db, repo, "waiter") }()
	time.Sleep(300 * time.Millisecond)
	close(abort)
	require.Error(t, <-retired)

	assert.NoError(t, <-result)
}

// A retired resource that an allocation holds locked is not waited for at all: the pool is
// exhausted at once for a request that finds only retired free-looking rows.
func TestAllocate_ARetiredResourceIsNotFreeLooking(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 1)
	last, _, err := repo.ListPoolResources(context.Background(), "RS_ONT", domain.PoolResourceFilter{State: domain.ResourceFree, Limit: 1})
	require.NoError(t, err)
	_, err = retireResource(t, db, "RS_ONT", last[0].ID, t0)
	require.NoError(t, err)

	start := time.Now()
	err = allocateOnce(db, repo, "waiter")

	assert.ErrorIs(t, err, domain.ErrPoolExhausted)
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestListPoolResources_FiltersAndPages(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	o := mustAllocate(t, db, repo, order("a", "RS_PORT"))
	all, total, err := repo.ListPoolResources(ctx, "RS_PORT", domain.PoolResourceFilter{Limit: 100})
	require.NoError(t, err)
	require.EqualValues(t, 8, total)
	_, err = retireResource(t, db, "RS_PORT", all[7].ID, t0)
	require.NoError(t, err)
	_, err = retireResource(t, db, "RS_PORT", o.Items[0].Resource.ID, t0)
	require.NoError(t, err)

	names := func(f domain.PoolResourceFilter) []string {
		got, _, err := repo.ListPoolResources(ctx, "RS_PORT", f)
		require.NoError(t, err)
		var out []string
		for _, r := range got {
			out = append(out, r.Value)
		}
		return out
	}
	assert.Len(t, names(domain.PoolResourceFilter{Limit: 100}), 8, "retired ones are listed")
	assert.Equal(t, []string{"OLT-01/1/2", "OLT-01/1/3", "OLT-01/1/4", "OLT-01/1/5", "OLT-01/1/6", "OLT-01/1/7"}, names(domain.PoolResourceFilter{State: "free", Limit: 100}))
	assert.Equal(t, []string{"OLT-01/1/1"}, names(domain.PoolResourceFilter{State: "allocated", Limit: 100}), "held, though retired")
	assert.Equal(t, []string{"OLT-01/1/1", "OLT-01/1/8"}, names(domain.PoolResourceFilter{State: "retired", Limit: 100}))
	assert.Equal(t, []string{"OLT-01/1/3", "OLT-01/1/4"}, names(domain.PoolResourceFilter{Offset: 2, Limit: 2}))

	_, total, err = repo.ListPoolResources(ctx, "RS_PORT", domain.PoolResourceFilter{State: "free", Offset: 5, Limit: 1})
	require.NoError(t, err)
	assert.EqualValues(t, 6, total, "the total is of the filter, not the page")
	other, _, err := repo.ListPoolResources(ctx, "RS_VLAN", domain.PoolResourceFilter{Limit: 100})
	require.NoError(t, err)
	assert.Len(t, other, 8, "another pool is not mixed in")
}

func TestPoolAdministration_Errors(t *testing.T) {
	ctx := context.Background()
	t.Run("writes outside a transaction", func(t *testing.T) {
		repo := repository.NewRepo(newDB(t))
		_, err := repo.AddPoolResource(ctx, "RS_PORT", "x")
		assert.ErrorIs(t, err, repository.ErrNoTransaction)
		_, err = repo.RetirePoolResource(ctx, "RS_PORT", "x", t0)
		assert.ErrorIs(t, err, repository.ErrNoTransaction)
	})
	t.Run("the statements fail", func(t *testing.T) {
		db := newDB(t)
		boom := failOnSQL(db, func(sql string) bool { return strings.Contains(sql, "pool_items") })
		_, err := addResource(t, db, "RS_PORT", "x")
		assert.ErrorIs(t, err, boom)
		_, err = retireResource(t, db, "RS_PORT", "7c9e6679-7425-40de-944b-e07fc1f90ae7", t0)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("listing fails", func(t *testing.T) {
		for _, kind := range []string{"count", "query"} {
			db := newDB(t)
			boom := failOn(db, kind, "pool_items")
			_, _, err := repository.NewRepo(db).ListPoolResources(ctx, "RS_PORT", domain.PoolResourceFilter{Limit: 1})
			assert.ErrorIs(t, err, boom, kind)
		}
	})
}

func TestMigrate_RetirementGoesDownAndKeepsTheResources(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	require.NoError(t, db.Exec("UPDATE pool_items SET retired_at = now() WHERE value = '100'").Error)
	require.NoError(t, repository.Steps(url, -1))
	var n int64
	require.NoError(t, db.Table("pool_items").Count(&n).Error)
	assert.EqualValues(t, 24, n)
	require.NoError(t, repository.Migrate(url))
}
