package repository_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/rating/internal/adapter/repository"
	"tmf/services/rating/internal/core/domain"
)

// usageCharge is the usage charge of a usage record: 10.00 net at 20% VAT for the whole quantity.
func usageCharge(usageID string) domain.Charge {
	return domain.Charge{
		ID: uuid.NewString(), CustomerID: "c1", OfferingID: "off-1", Type: domain.TypeUsage, Quantity: 1500,
		Net: 1000, TaxRate: "0.2000", Tax: 200, Gross: 1200, Currency: "EUR", RatedAt: t0,
		UsageID: usageID, UsageType: "data", UsageDate: t0.Add(-time.Hour),
	}
}

func createUsage(t *testing.T, repo *repository.Repo, tm *repository.GormTransactionManager, c domain.Charge) bool {
	t.Helper()
	var inserted bool
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) (err error) {
		inserted, err = repo.CreateUsageCharge(ctx, c)
		return err
	}))
	return inserted
}

func TestCreateUsageCharge_IsInsertedOncePerUsageID(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	first := usageCharge(uuid.NewString())

	assert.True(t, createUsage(t, repo, tm, first))

	changed := usageCharge(first.UsageID)
	changed.Net, changed.Gross = 1, 201
	assert.False(t, createUsage(t, repo, tm, changed), "a stored usage id is skipped, whatever else it says")

	stored, err := repo.GetUsageCharge(context.Background(), first.UsageID)
	require.NoError(t, err)
	assert.Equal(t, first, stored, "the first record is never replaced; no order, no item")
	byID, err := repo.GetCharge(context.Background(), first.ID)
	require.NoError(t, err)
	assert.Equal(t, first, byID)

	_, err = repo.GetUsageCharge(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestCreateUsageCharge_ConcurrentRedeliveriesInsertOnce(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	id := uuid.NewString()
	var wg sync.WaitGroup
	var inserted atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if createUsage(t, repo, tm, usageCharge(id)) {
				inserted.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, inserted.Load())
}

func TestUsageCharges_ListWithOrderChargesAndAreAudited(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	ctx := context.Background()

	u := usageCharge(uuid.NewString())
	u.RatedAt = t0.Add(time.Hour)
	o := charge(uuid.NewString(), "i1", domain.TypeRecurring)
	src := context.WithValue(ctx, rabbitmq.ContextKeyUserID, "mediation")
	require.NoError(t, tm.Run(src, func(ctx context.Context) error {
		_, err := repo.CreateUsageCharge(ctx, u)
		return err
	}))
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, err := repo.CreateCharges(ctx, []domain.Charge{o})
		return err
	}))

	got, total, err := repo.ListCharges(ctx, "c1", 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 2, total)
	assert.Equal(t, []domain.Charge{u, o}, got)

	var user string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'charges' ORDER BY action_tstamp_clk LIMIT 1`).Scan(&user).Error)
	assert.Equal(t, "mediation", user)
}

func TestTableKeepsUsageAndOrderChargesApart(t *testing.T) {
	for name, mutate := range map[string]func(*domain.Charge){
		"a usage charge with an order":  func(c *domain.Charge) { c.OrderID = uuid.NewString() },
		"a usage charge with an item":   func(c *domain.Charge) { c.ItemKey = "i1" },
		"a usage charge without a type": func(c *domain.Charge) { c.UsageType = "" },
		"a usage charge without a date": func(c *domain.Charge) { c.UsageDate = time.Time{} },
		"a usage charge without its id": func(c *domain.Charge) { c.UsageID = "" },
		"gross is not net plus tax":     func(c *domain.Charge) { c.Gross++ },
		"zero net":                      func(c *domain.Charge) { c.Net, c.Gross = 0, c.Tax },
	} {
		t.Run(name, func(t *testing.T) {
			db := newDB(t)
			c := usageCharge(uuid.NewString())
			mutate(&c)
			err := run(t, db, func(ctx context.Context) error {
				_, err := repository.NewRepo(db).CreateUsageCharge(ctx, c)
				return err
			})
			assert.Error(t, err)
		})
	}
	t.Run("an order charge with usage columns", func(t *testing.T) {
		db := newDB(t)
		c := charge(uuid.NewString(), "i1", domain.TypeRecurring)
		c.UsageID, c.UsageType, c.UsageDate = uuid.NewString(), "data", t0
		err := run(t, db, func(ctx context.Context) error {
			_, err := repository.NewRepo(db).CreateCharges(ctx, []domain.Charge{c})
			return err
		})
		assert.Error(t, err)
	})
}

func TestMigration3Down_DropsUsageChargesAndRestoresTheOrderSchema(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	createUsage(t, repo, tm, usageCharge(uuid.NewString()))
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, err := repo.CreateCharges(ctx, []domain.Charge{charge(uuid.NewString(), "i1", domain.TypeRecurring)})
		return err
	}))

	require.NoError(t, repository.Steps(url, -1))

	var n int64
	require.NoError(t, db.Table("charges").Count(&n).Error)
	assert.EqualValues(t, 1, n, "only the order charge is left")
	var cols int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'charges' AND column_name LIKE 'usage_%'`).Scan(&cols).Error)
	assert.Zero(t, cols)
	require.NoError(t, repository.Migrate(url), "up again")
}

func TestUsageDatabaseFailuresAreReturned(t *testing.T) {
	t.Run("insert", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "create", "charges")
		err := run(t, db, func(ctx context.Context) error {
			_, err := repository.NewRepo(db).CreateUsageCharge(ctx, usageCharge(uuid.NewString()))
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("lookup", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "charges")
		_, err := repository.NewRepo(db).GetUsageCharge(context.Background(), uuid.NewString())
		assert.ErrorIs(t, err, boom, "not a 404")
	})
	t.Run("no transaction", func(t *testing.T) {
		_, err := repository.NewRepo(newDB(t)).CreateUsageCharge(context.Background(), usageCharge(uuid.NewString()))
		assert.ErrorIs(t, err, repository.ErrNoTransaction)
	})
}
