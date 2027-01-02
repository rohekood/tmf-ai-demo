package repository_test

import (
	"context"
	"os"
	"strings"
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
		"negative net":                  func(c *domain.Charge) { c.Net, c.Gross = -1, c.Tax-1 },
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
	t.Run("an order charge with zero net", func(t *testing.T) {
		db := newDB(t)
		c := charge(uuid.NewString(), "i1", domain.TypeRecurring)
		c.Net, c.Tax, c.Gross = 0, 0, 0
		err := run(t, db, func(ctx context.Context) error {
			_, err := repository.NewRepo(db).CreateCharges(ctx, []domain.Charge{c})
			return err
		})
		assert.Error(t, err)
	})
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

	require.NoError(t, repository.Steps(url, -4), "the erasure migrations (6, 5), the outbox (4) and the usage charges (3)")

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

func TestFreeUsageCharge_IsStoredButNotListed(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	free := usageCharge(uuid.NewString())
	free.Net, free.Tax, free.Gross, free.TaxRate, free.Billed = 0, 0, 0, "0.0000", true

	assert.True(t, createUsage(t, repo, tm, free))
	assert.False(t, createUsage(t, repo, tm, free), "one row per usage id, free or not")
	stored, err := repo.GetUsageCharge(context.Background(), free.UsageID)
	require.NoError(t, err)
	assert.Equal(t, free, stored)

	got, total, err := repo.ListCharges(context.Background(), "c1", 0, 10)
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, got)
}

// An upgrade from version 2 with order charges in place: they survive with NULL usage columns and
// the new constraints hold from then on (docs/architecture/MIGRATIONS.md s.5 item 6).
func TestMigration3Up_UpgradesADatabaseWithOrderCharges(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 2))
	db := openDB(t, url)
	orders := []string{uuid.NewString(), uuid.NewString()}
	for i, o := range orders {
		require.NoError(t, db.Exec(`INSERT INTO charges (id, customer_id, order_id, item_key, offering_id, type, quantity,
			unit_minor, net_minor, tax_rate, tax_minor, gross_minor, currency, rated_at)
			VALUES (?, 'c1', ?, 'i1', 'off-1', 'recurring', 1, 1000, 1000, 0.2, 200, 1200, 'EUR', now() - make_interval(secs => ?))`,
			uuid.NewString(), o, i).Error)
	}

	require.NoError(t, repository.Migrate(url))

	var rows []struct {
		OrderID            string
		UsageID, UsageType *string
		UsageDate          *time.Time
		NetMinor           int64
	}
	require.NoError(t, db.Raw(`SELECT order_id::text AS order_id, usage_id, usage_type, usage_date, net_minor FROM charges ORDER BY rated_at`).Scan(&rows).Error)
	require.Len(t, rows, 2, "the order charges survive")
	for _, r := range rows {
		assert.Contains(t, orders, r.OrderID)
		assert.Nil(t, r.UsageID)
		assert.Nil(t, r.UsageType)
		assert.Nil(t, r.UsageDate)
		assert.EqualValues(t, 1000, r.NetMinor)
	}

	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	// UNIQUE: the usage id is taken once; CHECK: a row mixing both kinds is refused.
	u := usageCharge(uuid.NewString())
	assert.True(t, createUsage(t, repo, tm, u))
	assert.False(t, createUsage(t, repo, tm, usageCharge(u.UsageID)))
	mixed := usageCharge(uuid.NewString())
	mixed.OrderID, mixed.ItemKey = orders[0], "i2"
	err := run(t, db, func(ctx context.Context) error {
		_, err := repo.CreateUsageCharge(ctx, mixed)
		return err
	})
	assert.Error(t, err)
	var n int64
	require.NoError(t, db.Table("charges").Count(&n).Error)
	assert.EqualValues(t, 3, n)
}

func TestMigration3_SetsALockTimeoutAndTheDownFileSaysItIsLossy(t *testing.T) {
	up, err := os.ReadFile("migrations/000003_usage_charges.up.sql")
	require.NoError(t, err)
	assert.Contains(t, string(up), "SET LOCAL lock_timeout = '5s';")
	down, err := os.ReadFile("migrations/000003_usage_charges.down.sql")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(down), "-- LOSSY: "))
	assert.Contains(t, string(down), "SET LOCAL lock_timeout = '5s';")
}
