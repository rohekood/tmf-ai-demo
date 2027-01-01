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

	released := held.Cancel("", t0)
	mustRelease(t, db, repo, held, released)

	assert.ErrorIs(t, allocateOnce(db, repo, "after"), domain.ErrPoolExhausted, "the released one stays retired")
	states, _, err := repo.ListPoolResources(context.Background(), "RS_ONT", domain.PoolResourceFilter{State: domain.ResourceRetired, Limit: 10})
	require.NoError(t, err)
	require.Len(t, states, 1)
	assert.False(t, states[0].Allocated)
}

// reportPID sends the pid of the backend that runs the caller's transaction, so that
// waitUntilBlocked looks at that backend and no other.
func reportPID(ctx context.Context, pids chan<- int64) error {
	tx, err := repository.WriteTx(ctx)
	if err != nil {
		return err
	}
	var pid int64
	if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
		return err
	}
	pids <- pid // buffered
	return nil
}

// waitUntilBlocked polls pg_stat_activity until the backend of the waiter under test (the pid it
// reported, see reportPID) waits for a lock that another backend holds, so the test goes on only
// once the waiter is really blocked: no sleep to hope for it. Other lock-waiting backends of the
// database do not count. It fails when the waiter ended instead (result) or never blocked within
// the deadline.
func waitUntilBlocked[T any](t *testing.T, db *gorm.DB, pids <-chan int64, result <-chan T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var pid int64
	select {
	case pid = <-pids:
	case got := <-result:
		t.Fatalf("the waiter ended with %v before it reported its backend", got)
	case <-time.After(10 * time.Second):
		t.Fatal("the waiter did not report its backend within 10s")
	}
	for time.Now().Before(deadline) {
		select {
		case got := <-result:
			t.Fatalf("the statement must wait for the lock holder, but it ended with %v", got)
		default:
		}
		var blocked int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM pg_stat_activity
WHERE pid = ? AND wait_event_type = 'Lock' AND cardinality(pg_blocking_pids(pid)) > 0`, pid).Scan(&blocked).Error)
		if blocked > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("backend %d did not wait for a lock within 10s", pid)
}

// holdLast allocates the last free ONT in a transaction of its own and holds it, uncommitted, until
// the returned func is called, which then commits or rolls back.
func holdLast(t *testing.T, db *gorm.DB, repo *repository.Repo, external string) (end func(commit bool), done <-chan error) {
	t.Helper()
	o := order(external, "RS_ONT")
	holding, finish, result := make(chan struct{}), make(chan bool), make(chan error, 1)
	go func() {
		result <- repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
			if _, _, err := repo.CreateOrder(ctx, o); err != nil {
				return err
			}
			if _, err := repo.Allocate(ctx, o.Items[0].UID, "RS_ONT", t0); err != nil {
				return err
			}
			close(holding)
			if <-finish {
				return nil
			}
			return errors.New("rolled back")
		})
	}()
	select {
	case <-holding:
	case err := <-result:
		t.Fatalf("the holder ended before it held the resource: %v", err)
	}
	return func(commit bool) { finish <- commit }, result
}

// A retirement of a resource that an uncommitted allocation holds waits for that transaction. When
// it commits, the resource is allocated and retired (the order keeps it); when it rolls back, the
// resource is retired and free.
func TestRetirePoolResource_WaitsBehindAnUncommittedAllocation(t *testing.T) {
	for _, commit := range []bool{true, false} {
		t.Run(fmt.Sprint("commit=", commit), func(t *testing.T) {
			db := newDB(t)
			repo := repository.NewRepo(db)
			takeAll(t, db, repo, 1)
			last, _, err := repo.ListPoolResources(context.Background(), "RS_ONT", domain.PoolResourceFilter{State: domain.ResourceFree, Limit: 1})
			require.NoError(t, err)
			end, held := holdLast(t, db, repo, "holder")

			type outcome struct {
				res domain.PoolResource
				err error
			}
			retired, pids := make(chan outcome, 1), make(chan int64, 1)
			go func() {
				var o outcome
				o.err = repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
					if err := reportPID(ctx, pids); err != nil {
						return err
					}
					var err error
					o.res, err = repo.RetirePoolResource(ctx, "RS_ONT", last[0].ID, t0)
					return err
				})
				retired <- o
			}()
			waitUntilBlocked(t, db, pids, retired)
			end(commit)
			require.Equal(t, commit, <-held == nil)

			o := <-retired
			require.NoError(t, o.err)
			assert.True(t, o.res.Retired())
			assert.Equal(t, commit, o.res.Allocated, "the committed order keeps its resource, the rolled back one frees it")
			pool, err := repo.GetPool(context.Background(), "RS_ONT")
			require.NoError(t, err)
			assert.Equal(t, 1, pool.Retired)
			assert.ErrorIs(t, allocateOnce(db, repo, "after"), domain.ErrPoolExhausted, "retired either way")
		})
	}
}

// The wait must not block on a retired row: the free-looking rows are a retired one that a foreign
// transaction holds locked (the oldest) and a live one that an allocation holds uncommitted. When
// the allocation rolls back the waiter takes the live row at once, although the retired row stays
// locked: a wait that picked the retired row (waitSQL without retired_at IS NULL) would stay
// blocked on it.
func TestAllocate_TheWaitIgnoresARetiredLockedRow(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	takeAll(t, db, repo, 2)
	free, _, err := repo.ListPoolResources(context.Background(), "RS_ONT", domain.PoolResourceFilter{State: domain.ResourceFree, Limit: 2})
	require.NoError(t, err)
	_, err = retireResource(t, db, "RS_ONT", free[0].ID, t0) // the oldest free one
	require.NoError(t, err)

	locked, unlock, lockDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		lockDone <- repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
			tx, err := repository.WriteTx(ctx)
			if err != nil {
				return err
			}
			if err := tx.Exec("SELECT id FROM pool_items WHERE id = ? FOR UPDATE", free[0].ID).Error; err != nil {
				return err
			}
			close(locked)
			<-unlock
			return nil
		})
	}()
	select {
	case <-locked:
	case err := <-lockDone:
		t.Fatalf("the lock holder ended before it held the row: %v", err)
	}
	end, held := holdLast(t, db, repo, "holder") // takes the live row

	result, pids := make(chan error, 1), make(chan int64, 1)
	go func() { result <- allocateReporting(db, repo, "waiter", pids) }()
	waitUntilBlocked(t, db, pids, result)
	end(false)
	require.Error(t, <-held)

	var waiter error
	select {
	case waiter = <-result:
	case <-time.After(5 * time.Second):
		t.Error("the waiter is blocked on the retired row")
		close(unlock) // let it go on, to end the goroutine
		waiter = <-result
		unlock = nil
	}
	assert.NoError(t, waiter, "the live row is taken once its holder rolled back")
	if unlock != nil {
		close(unlock)
	}
	require.NoError(t, <-lockDone)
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
	select {
	case <-retiring:
	case err := <-retired:
		t.Fatalf("the retiring transaction ended before it held the row: %v", err)
	}
	result, pids := make(chan error, 1), make(chan int64, 1)
	go func() { result <- allocateReporting(db, repo, "waiter", pids) }()
	// Retired but uncommitted: the resource still looks free, so the allocation waits for it.
	waitUntilBlocked(t, db, pids, result)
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
	select {
	case <-retiring:
	case err := <-retired:
		t.Fatalf("the retiring transaction ended before it held the row: %v", err)
	}
	result, pids := make(chan error, 1), make(chan int64, 1)
	go func() { result <- allocateReporting(db, repo, "waiter", pids) }()
	waitUntilBlocked(t, db, pids, result)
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
	seedPools(t, db)
	require.NoError(t, db.Exec("UPDATE pool_items SET retired_at = now() WHERE value = '100'").Error)
	require.NoError(t, repository.Steps(url, -5)) // the cancelled check and its validation, the item release columns, the order item columns, then the retirement
	var n int64
	require.NoError(t, db.Table("pool_items").Count(&n).Error)
	assert.EqualValues(t, 24, n)
	require.NoError(t, repository.Migrate(url))
}
