package repository_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/source"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/rating/internal/adapter/repository"
	"tmf/services/rating/internal/core/domain"
)

var t0 = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

// charge is a recurring or oneTime charge of the order's item: 2 x 49.99 net at 20% VAT.
func charge(orderID, item, typ string) domain.Charge {
	return domain.Charge{
		ID: uuid.NewString(), CustomerID: "c1", OrderID: orderID, ItemKey: item, OfferingID: "off-1", Type: typ,
		Quantity: 2, UnitAmount: 4999, Net: 9998, TaxRate: "0.2000", Tax: 2000, Gross: 11998, Currency: "EUR", RatedAt: t0,
	}
}

func TestMigrate_AppliesAndIsIdempotent(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Migrate(url), "a second run has nothing to apply")

	assert.ErrorContains(t, repository.Migrate("postgres://nobody@127.0.0.1:1/none?sslmode=disable"), "failed to initialize migrations")
	restore := repository.SetNewSource(func() (source.Driver, error) { return nil, errors.New("no files") })
	defer restore()
	assert.ErrorContains(t, repository.Migrate(url), "failed to read the embedded migrations")
}

func TestMigrate_ReportsAConflictingSchema(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, openDB(t, url).Exec("CREATE TABLE charges (id int)").Error)
	assert.ErrorContains(t, repository.Migrate(url), "failed to run migrations")
}

func TestMigrations_DownAndUpAgain(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -6))
	var n int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'charges'`).Scan(&n).Error)
	assert.Zero(t, n)
	require.NoError(t, repository.Migrate(url))
}

func TestEveryTableHasTheAuditTrigger(t *testing.T) {
	db := newDB(t)
	var tables []string
	require.NoError(t, db.Raw(`SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND table_name NOT IN ('schema_migrations', 'outbox_events', 'erased_customers')`).Scan(&tables).Error)
	// outbox_events is deliberately not audited (migration 000004): transient relay bookkeeping. The
	// tombstone ledger (000005) holds an HMAC and a date, no personal data, and is not audited.
	require.ElementsMatch(t, []string{"charges"}, tables)
	for _, table := range tables {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.triggers
			WHERE event_object_table = ? AND trigger_name = 'audit_trigger'`, table).Scan(&n).Error)
		assert.Positive(t, n, table+" must be audited")
	}
}

func TestEveryWriteIsAuditedAsTheActingUser(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)

	alice := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, tm.Run(alice, func(ctx context.Context) error {
		_, err := repo.CreateCharges(ctx, []domain.Charge{charge(uuid.NewString(), "i1", domain.TypeRecurring)})
		return err
	}))
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		_, err := repo.CreateCharges(ctx, []domain.Charge{charge(uuid.NewString(), "i1", domain.TypeRecurring)})
		return err
	}))

	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'charges' ORDER BY action_tstamp_clk`).Scan(&users).Error)
	assert.Equal(t, []string{"alice", repository.SystemUser}, users, "no user in the context: the service's system user, never the database login")
	assert.Equal(t, "system.rating", repository.SystemUser)
}

// The idempotency: a charge whose (order, item, type) is stored is skipped, whatever its other
// fields say, and only the charges that were really inserted are counted.
func TestCreateCharges_AreInsertedOncePerOrderItemAndType(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	order := uuid.NewString()
	first := []domain.Charge{charge(order, "i1", domain.TypeRecurring), charge(order, "i1", domain.TypeOneTime)}

	var n []domain.Charge
	require.NoError(t, run(t, db, func(ctx context.Context) (err error) { n, err = repo.CreateCharges(ctx, first); return err }))
	assert.Equal(t, first, n)

	changed := charge(order, "i1", domain.TypeRecurring)
	changed.Net, changed.Gross = 1, 2001
	again := []domain.Charge{changed, charge(order, "i1", domain.TypeOneTime), charge(order, "i2", domain.TypeRecurring)}
	require.NoError(t, run(t, db, func(ctx context.Context) (err error) { n, err = repo.CreateCharges(ctx, again); return err }))
	assert.Equal(t, []domain.Charge{again[2]}, n, "only the new item is inserted and returned")

	var rows int64
	require.NoError(t, db.Table("charges").Where("order_id = ?", order).Count(&rows).Error)
	assert.EqualValues(t, 3, rows)
	stored, err := repo.GetCharge(context.Background(), first[0].ID)
	require.NoError(t, err)
	assert.Equal(t, first[0], stored, "the stored record is the first one, never replaced")

	require.NoError(t, run(t, db, func(ctx context.Context) (err error) { n, err = repo.CreateCharges(ctx, again); return err }))
	assert.Empty(t, n, "a full redelivery inserts nothing")
}

func TestCreateCharges_ConcurrentRedeliveriesInsertOnce(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	order := uuid.NewString()
	var wg sync.WaitGroup
	var inserted atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cs := []domain.Charge{charge(order, "i1", domain.TypeRecurring), charge(order, "i1", domain.TypeOneTime)}
			assert.NoError(t, run(t, db, func(ctx context.Context) error {
				n, err := repo.CreateCharges(ctx, cs)
				inserted.Add(int64(len(n)))
				return err
			}))
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 2, inserted.Load())
}

// The table refuses what the domain must never produce, so a bug cannot persist a wrong amount.
func TestTableRefusesWrongAmounts(t *testing.T) {
	for name, mutate := range map[string]func(*domain.Charge){
		"gross is not net plus tax": func(c *domain.Charge) { c.Gross++ },
		"zero net":                  func(c *domain.Charge) { c.Net, c.Gross = 0, c.Tax },
		"negative tax":              func(c *domain.Charge) { c.Tax, c.Gross = -1, c.Net-1 },
		"tax rate above one":        func(c *domain.Charge) { c.TaxRate = "1.5000" },
		"zero quantity":             func(c *domain.Charge) { c.Quantity = 0 },
		"unknown type":              func(c *domain.Charge) { c.Type = "refund" },
	} {
		t.Run(name, func(t *testing.T) {
			db := newDB(t)
			c := charge(uuid.NewString(), "i1", domain.TypeRecurring)
			mutate(&c)
			err := run(t, db, func(ctx context.Context) error {
				_, err := repository.NewRepo(db).CreateCharges(ctx, []domain.Charge{c})
				return err
			})
			assert.Error(t, err)
		})
	}
}

func TestListAndGetCharges(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	order := uuid.NewString()
	older := charge(order, "i1", domain.TypeRecurring)
	older.RatedAt = t0.Add(-time.Hour)
	newer := charge(order, "i1", domain.TypeOneTime)
	other := charge(uuid.NewString(), "i1", domain.TypeRecurring)
	other.CustomerID = "c2"
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, err := repo.CreateCharges(ctx, []domain.Charge{older, newer, other})
		return err
	}))

	got, total, err := repo.ListCharges(ctx, "c1", 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 2, total)
	assert.Equal(t, []domain.Charge{newer, older}, got, "newest first")
	got, total, err = repo.ListCharges(ctx, "c1", 1, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 2, total, "the total ignores the page")
	assert.Equal(t, []domain.Charge{older}, got)
	got, total, err = repo.ListCharges(ctx, "nobody", 0, 10)
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, got)

	one, err := repo.GetCharge(ctx, other.ID)
	require.NoError(t, err)
	assert.Equal(t, other, one)
	_, err = repo.GetCharge(ctx, uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestOrderRated(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	order := uuid.NewString()
	rated, err := repo.OrderRated(ctx, order)
	require.NoError(t, err)
	assert.False(t, rated, "no charge yet")

	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, err := repo.CreateCharges(ctx, []domain.Charge{charge(order, "i1", domain.TypeRecurring)})
		return err
	}))
	rated, err = repo.OrderRated(ctx, order)
	require.NoError(t, err)
	assert.True(t, rated)
	rated, err = repo.OrderRated(ctx, uuid.NewString())
	require.NoError(t, err)
	assert.False(t, rated, "another order is not rated")
}

func TestWritesRefuseAContextWithoutATransaction(t *testing.T) {
	repo := repository.NewRepo(newDB(t))
	_, err := repo.CreateCharges(context.Background(), []domain.Charge{charge(uuid.NewString(), "i1", domain.TypeRecurring)})
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
}

// failOn makes every statement of the kind on the table fail with the returned error.
func failOn(db *gorm.DB, kind, table string) error {
	boom := errors.New("injected " + kind + " failure on " + table)
	fail := func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			_ = tx.AddError(boom)
		}
	}
	name := "fail:" + kind + ":" + table
	switch kind {
	case "query":
		_ = db.Callback().Query().Before("gorm:query").Register(name, fail)
	case "create":
		_ = db.Callback().Create().Before("gorm:create").Register(name, fail)
	}
	return boom
}

func TestDatabaseFailuresAreReturned(t *testing.T) {
	ctx := context.Background()
	t.Run("insert", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "create", "charges")
		err := run(t, db, func(ctx context.Context) error {
			_, err := repository.NewRepo(db).CreateCharges(ctx, []domain.Charge{charge(uuid.NewString(), "i1", domain.TypeRecurring)})
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("list and get", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "charges")
		repo := repository.NewRepo(db)
		_, _, err := repo.ListCharges(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
		_, err = repo.GetCharge(ctx, uuid.NewString())
		assert.ErrorIs(t, err, boom, "a failure that is not a missing row is not a 404")
		_, err = repo.OrderRated(ctx, uuid.NewString())
		assert.ErrorIs(t, err, boom)
	})
	t.Run("the page query after the count", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		calls := 0
		boom := errors.New("page failed")
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail-second", func(tx *gorm.DB) {
			calls++
			if calls == 2 {
				_ = tx.AddError(boom)
			}
		}))
		_, _, err := repo.ListCharges(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
	})
}
