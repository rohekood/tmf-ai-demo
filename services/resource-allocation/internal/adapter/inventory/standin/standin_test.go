package standin_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/resource-allocation/internal/adapter/inventory/standin"
	"tmf/services/resource-allocation/internal/adapter/repository"
	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/core/ports"
	"tmf/services/resource-allocation/internal/core/ports/inventorycontract"
)

var errBoom = errors.New("boom")

// transactional runs every call of the stand-in in a transaction of its own, as the use case does
// around the order (the stand-in writes in the context's transaction), and stores the order item
// a reservation is for first: the pool row points at it.
type transactional struct {
	*standin.StandIn
	db *gorm.DB
	tm *repository.GormTransactionManager
}

func (x transactional) Reserve(ctx context.Context, r domain.ReserveRequest) (got domain.Allocation, err error) {
	if err := ctx.Err(); err != nil {
		return domain.Allocation{}, err
	}
	err = x.tm.Run(ctx, func(ctx context.Context) error {
		if r.Validate() == nil && domain.IsCanonicalUUID(r.Key) {
			o := domain.Order{
				ID: uuid.NewString(), ExternalID: r.Key, State: domain.StateCompleted,
				Items: []domain.OrderItem{{UID: r.Key, ID: "1", Action: domain.ActionAdd, SpecificationID: r.SpecificationID, State: domain.StateCompleted}},
			}
			if _, _, err := repository.NewRepo(x.db).CreateOrder(ctx, o); err != nil {
				return err
			}
		}
		var err error
		got, err = x.StandIn.Reserve(ctx, r)
		return err
	})
	return got, err
}

func (x transactional) Release(ctx context.Context, keys []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return x.tm.Run(ctx, func(ctx context.Context) error { return x.StandIn.Release(ctx, keys) })
}

func stocked(t *testing.T, ports map[string][]string) (transactional, *gorm.DB) {
	t.Helper()
	db := newDB(t)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	for spec, values := range ports {
		for _, v := range values {
			require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
				_, err := repo.AddPoolResource(ctx, spec, v)
				return err
			}))
		}
	}
	return transactional{StandIn: standin.New(repo), db: db, tm: tm}, db
}

// The stand-in keeps the contract every network inventory adapter keeps
// (docs/interfaces/external/network-inventory.md): RS_PORT is stocked, RS_VLAN exists and is
// empty, and no pool exists for RS_NONE.
func TestStandIn_KeepsTheInventoryContract(t *testing.T) {
	inv, _ := stocked(t, map[string][]string{"RS_PORT": {"OLT-01/1/1", "OLT-01/1/2", "OLT-01/1/3"}})

	inventorycontract.Run(t, inv, inventorycontract.Fixture{Stocked: "RS_PORT", Exhausted: "RS_VLAN", Unknown: "RS_NONE"})
}

func TestStandIn_ReservesTheOldestFreeResourceAndTakesItBackOnRelease(t *testing.T) {
	inv, _ := stocked(t, map[string][]string{"RS_PORT": {"a", "b"}})
	ctx := context.Background()
	k1, k2 := uuid.NewString(), uuid.NewString()

	first, err := inv.Reserve(ctx, domain.ReserveRequest{Key: k1, SpecificationID: "RS_PORT"})
	require.NoError(t, err)
	second, err := inv.Reserve(ctx, domain.ReserveRequest{Key: k2, SpecificationID: "RS_PORT"})
	require.NoError(t, err)
	assert.Equal(t, "a", first.Value, "oldest first")
	assert.Equal(t, "b", second.Value)
	_, err = inv.Reserve(ctx, domain.ReserveRequest{Key: uuid.NewString(), SpecificationID: "RS_PORT"})
	assert.ErrorIs(t, err, domain.ErrPoolExhausted)

	pool, err := inv.Pool(ctx, "RS_PORT")
	require.NoError(t, err)
	assert.Equal(t, domain.Pool{SpecificationID: "RS_PORT", Name: "OLT access port", Type: "port", Total: 2, Allocated: 2}, pool)
	pools, err := inv.Pools(ctx)
	require.NoError(t, err)
	assert.Len(t, pools, 3, "every specification of the catalog has a pool, an empty one too")

	require.NoError(t, inv.Release(ctx, []string{k1}))
	again, err := inv.Reserve(ctx, domain.ReserveRequest{Key: uuid.NewString(), SpecificationID: "RS_PORT"})
	require.NoError(t, err)
	assert.Equal(t, first, again, "the freed resource is the oldest free one")
}

func TestStandIn_RefusesWhatItCannotServe(t *testing.T) {
	inv, _ := stocked(t, nil)
	ctx := context.Background()

	for name, r := range map[string]domain.ReserveRequest{
		"no key":                {SpecificationID: "RS_PORT"},
		"a key that is no UUID": {Key: "item-1", SpecificationID: "RS_PORT"},
	} {
		_, err := inv.StandIn.Reserve(ctx, r)
		assert.ErrorIs(t, err, domain.ErrInvalidRequest, name)
	}
	_, err := inv.StandIn.Reserve(ctx, domain.ReserveRequest{Key: "item-1", SpecificationID: "RS_PORT"})
	assert.ErrorContains(t, err, "whose key is a UUID")
	// Outside a transaction a write is refused by the repository, whatever the stand-in thinks.
	_, err = inv.StandIn.Reserve(ctx, domain.ReserveRequest{Key: uuid.NewString(), SpecificationID: "RS_PORT"})
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, inv.StandIn.Release(ctx, []string{uuid.NewString()}), repository.ErrNoTransaction)
}

func TestStandIn_OffersThePoolAdministration(t *testing.T) {
	inv, _ := stocked(t, nil)
	var _ ports.PoolAdmin = inv.StandIn
	ctx := context.Background()

	require.NoError(t, inv.tm.Run(ctx, func(ctx context.Context) error {
		_, err := inv.AddPoolResource(ctx, "RS_VLAN", "100")
		return err
	}))
	got, total, err := inv.ListPoolResources(ctx, "RS_VLAN", domain.PoolResourceFilter{Limit: 10})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	assert.Equal(t, "100", got[0].Value)
}

func TestDefaultPools(t *testing.T) {
	pools := standin.DefaultPools()

	require.Len(t, pools, 3)
	assert.Equal(t, "RS_PORT", pools[0].SpecificationID)
	assert.Equal(t, []string{"OLT-01/1/1", "OLT-01/1/2", "OLT-01/1/3", "OLT-01/1/4", "OLT-01/1/5", "OLT-01/1/6", "OLT-01/1/7", "OLT-01/1/8"}, pools[0].Values)
	assert.Equal(t, "RS_VLAN", pools[1].SpecificationID)
	assert.Equal(t, []string{"100", "101", "102", "103", "104", "105", "106", "107"}, pools[1].Values)
	assert.Equal(t, "RS_ONT", pools[2].SpecificationID)
	assert.Equal(t, "ONT-0001", pools[2].Values[0])
	assert.Equal(t, "ONT-0008", pools[2].Values[7])
}

func TestSeed_LoadsTheFixtureStockIntoAnEmptyStockOnly(t *testing.T) {
	inv, _ := stocked(t, nil)
	ctx := context.Background()

	seeded, err := inv.Seed(ctx, inv.tm)
	require.NoError(t, err)
	assert.True(t, seeded)
	pools, err := inv.Pools(ctx)
	require.NoError(t, err)
	for _, p := range pools {
		assert.Equal(t, 8, p.Total, p.SpecificationID)
	}

	// A second start, or a database whose stock came from the old migrations, is left alone.
	seeded, err = inv.Seed(ctx, inv.tm)
	require.NoError(t, err)
	assert.False(t, seeded)
	require.NoError(t, inv.tm.Run(ctx, func(ctx context.Context) error {
		_, err := inv.RetirePoolResource(ctx, "RS_PORT", mustFirst(t, inv, "RS_PORT"), t0)
		return err
	}))
	_, err = inv.Seed(ctx, inv.tm)
	require.NoError(t, err)
	pool, err := inv.Pool(ctx, "RS_PORT")
	require.NoError(t, err)
	assert.Equal(t, 7, pool.Total, "an operator's edit is not undone")
}

func TestSeed_AnyStockAtAllIsLeftAlone(t *testing.T) {
	inv, _ := stocked(t, map[string][]string{"RS_ONT": {"ONT-X"}})

	seeded, err := inv.Seed(context.Background(), inv.tm)

	require.NoError(t, err)
	assert.False(t, seeded, "one pool has stock: the database is not new")
	pool, err := inv.Pool(context.Background(), "RS_PORT")
	require.NoError(t, err)
	assert.Zero(t, pool.Total)
}

// fakePools is a Repo whose calls answer what the test sets.
type fakePools struct {
	standin.Repo
	listErr, addErr error
	total           int64
	added           []string
}

func (f *fakePools) ListPoolResources(context.Context, string, domain.PoolResourceFilter) ([]domain.PoolResource, int64, error) {
	return nil, f.total, f.listErr
}

func (f *fakePools) AddPoolResource(_ context.Context, spec, v string) (domain.PoolResource, error) {
	f.added = append(f.added, spec+"/"+v)
	return domain.PoolResource{}, f.addErr
}

type passTM struct{ err error }

func (p passTM) Run(ctx context.Context, fn func(context.Context) error) error {
	if p.err != nil {
		return p.err
	}
	return fn(ctx)
}

func TestSeed_Failures(t *testing.T) {
	ctx := context.Background()
	t.Run("the stock cannot be read", func(t *testing.T) {
		seeded, err := standin.New(&fakePools{listErr: errBoom}).Seed(ctx, passTM{})
		assert.ErrorIs(t, err, errBoom)
		assert.ErrorContains(t, err, "failed to read the pool of RS_PORT")
		assert.False(t, seeded)
	})
	t.Run("a resource cannot be added", func(t *testing.T) {
		f := &fakePools{addErr: errBoom}
		seeded, err := standin.New(f).Seed(ctx, passTM{})
		assert.ErrorIs(t, err, errBoom)
		assert.ErrorContains(t, err, "failed to seed OLT-01/1/1 in the pool of RS_PORT")
		assert.False(t, seeded)
		assert.Len(t, f.added, 1, "it stops at the first failure")
	})
	t.Run("the transaction fails", func(t *testing.T) {
		seeded, err := standin.New(&fakePools{}).Seed(ctx, passTM{err: errBoom})
		assert.ErrorIs(t, err, errBoom)
		assert.False(t, seeded)
	})
	t.Run("another replica seeded the same values meanwhile", func(t *testing.T) {
		f := &fakePools{addErr: domain.ErrConflict}
		seeded, err := standin.New(f).Seed(ctx, passTM{})
		require.NoError(t, err)
		assert.True(t, seeded)
		assert.Len(t, f.added, 24, "every value is tried and a conflict is no failure")
	})
}

var t0 = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

func mustFirst(t *testing.T, inv transactional, spec string) string {
	t.Helper()
	got, _, err := inv.ListPoolResources(context.Background(), spec, domain.PoolResourceFilter{Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, got)
	return got[0].ID
}

// The stand-in itself, not the transaction around it, refuses a call whose context is done.
func TestStandIn_AnEndedContextIsAnErrorBeforeAnyStatement(t *testing.T) {
	inv, _ := stocked(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := inv.StandIn.Reserve(ctx, domain.ReserveRequest{Key: uuid.NewString(), SpecificationID: "RS_PORT"})
	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorIs(t, inv.StandIn.Release(ctx, []string{uuid.NewString()}), context.Canceled)
	_, err = inv.Pool(ctx, "RS_PORT")
	assert.ErrorIs(t, err, context.Canceled)
	_, err = inv.Pools(ctx)
	assert.ErrorIs(t, err, context.Canceled)
}
