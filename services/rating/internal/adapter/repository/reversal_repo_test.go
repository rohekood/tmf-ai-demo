package repository_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/rating/internal/adapter/repository"
	"tmf/services/rating/internal/core/domain"
)

var reversedAt = time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)

// store inserts the charges in one transaction.
func store(t *testing.T, db *gorm.DB, cs ...domain.Charge) {
	t.Helper()
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, err := repository.NewRepo(db).CreateCharges(ctx, cs)
		return err
	}))
}

func reverse(t *testing.T, db *gorm.DB, order string) []domain.Charge {
	t.Helper()
	var got []domain.Charge
	require.NoError(t, run(t, db, func(ctx context.Context) (err error) {
		got, err = repository.NewRepo(db).ReverseOrderCharges(ctx, order, reversedAt)
		return err
	}))
	return got
}

func reversalCount(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Table("charge_reversals").Count(&n).Error)
	return n
}

// A reversal is a record beside the charge: it is made once per charge, for the charges of that
// order only, and the charge itself is not changed.
func TestReverseOrderCharges_ReversesEachChargeOfTheOrderOnce(t *testing.T) {
	db := newDB(t)
	order, other := uuid.NewString(), uuid.NewString()
	rec, fee, foreign := charge(order, "i1", domain.TypeRecurring), charge(order, "i1", domain.TypeOneTime), charge(other, "i1", domain.TypeRecurring)
	store(t, db, rec, fee, foreign)
	createUsage(t, repository.NewRepo(db), repository.NewTransactionManager(db), usageCharge(uuid.NewString()))

	got := reverse(t, db, order)

	require.Len(t, got, 2)
	assert.ElementsMatch(t, []string{rec.ID, fee.ID}, []string{got[0].ID, got[1].ID})
	for _, c := range got {
		assert.Equal(t, reversedAt, c.ReversedAt)
		assert.EqualValues(t, 11998, c.Gross, "the charge keeps its amounts")
	}
	assert.EqualValues(t, 2, reversalCount(t, db), "not the other order's charge, not the usage charge")

	assert.Empty(t, reverse(t, db, order), "a second cancel reverses nothing")
	assert.EqualValues(t, 2, reversalCount(t, db))
	assert.Empty(t, reverse(t, db, uuid.NewString()), "an order with no charges is a no-op")

	var charges int64
	require.NoError(t, db.Table("charges").Count(&charges).Error)
	assert.EqualValues(t, 4, charges, "no charge is deleted")
}

// A charge rated after the first cancel (a late rating of the same order) is reversed by the next.
func TestReverseOrderCharges_ReversesOnlyWhatIsNotReversedYet(t *testing.T) {
	db := newDB(t)
	order := uuid.NewString()
	first := charge(order, "i1", domain.TypeRecurring)
	store(t, db, first)
	require.Len(t, reverse(t, db, order), 1)
	late := charge(order, "i2", domain.TypeRecurring)
	store(t, db, late)

	got := reverse(t, db, order)

	require.Len(t, got, 1)
	assert.Equal(t, late.ID, got[0].ID)
}

// Two replicas handling the same cancel reverse every charge exactly once between them.
func TestReverseOrderCharges_ConcurrentCancelsReverseOnce(t *testing.T) {
	db := newDB(t)
	order := uuid.NewString()
	store(t, db, charge(order, "i1", domain.TypeRecurring), charge(order, "i1", domain.TypeOneTime), charge(order, "i2", domain.TypeRecurring))

	var wg sync.WaitGroup
	results := make([][]domain.Charge, 6)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = run(t, db, func(ctx context.Context) (err error) {
				results[i], err = repository.NewRepo(db).ReverseOrderCharges(ctx, order, reversedAt)
				return err
			})
		}()
	}
	wg.Wait()

	total := 0
	for _, r := range results {
		total += len(r)
	}
	assert.Equal(t, 3, total, "each charge is reversed by exactly one caller")
	assert.EqualValues(t, 3, reversalCount(t, db))
}

func TestOrderChargesListAndGet_SayWhenAChargeWasReversed(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	order := uuid.NewString()
	rec, fee := charge(order, "i1", domain.TypeRecurring), charge(order, "i1", domain.TypeOneTime)
	fee.RatedAt = t0.Add(time.Minute)
	store(t, db, rec, fee)

	before, err := repo.OrderCharges(ctx, order)
	require.NoError(t, err)
	assert.Equal(t, []domain.Charge{rec, fee}, before, "oldest first, none reversed")
	none, err := repo.OrderCharges(ctx, uuid.NewString())
	require.NoError(t, err)
	assert.Empty(t, none)

	reverse(t, db, order)
	rec.ReversedAt, fee.ReversedAt = reversedAt, reversedAt

	after, err := repo.OrderCharges(ctx, order)
	require.NoError(t, err)
	assert.Equal(t, []domain.Charge{rec, fee}, after)
	one, err := repo.GetCharge(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, rec, one)
	listed, total, err := repo.ListCharges(ctx, "c1", 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 2, total, "a reversed charge is still listed")
	assert.Equal(t, []domain.Charge{fee, rec}, listed)
}

func TestReversalsAreAuditedAsTheActingUser(t *testing.T) {
	db := newDB(t)
	order := uuid.NewString()
	store(t, db, charge(order, "i1", domain.TypeRecurring))

	alice := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, repository.NewTransactionManager(db).Run(alice, func(ctx context.Context) error {
		_, err := repository.NewRepo(db).ReverseOrderCharges(ctx, order, reversedAt)
		return err
	}))

	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'charge_reversals'`).Scan(&users).Error)
	assert.Equal(t, []string{"alice"}, users)
}

func TestReverseOrderCharges_RefusesAContextWithoutATransaction(t *testing.T) {
	_, err := repository.NewRepo(newDB(t)).ReverseOrderCharges(context.Background(), uuid.NewString(), reversedAt)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
}

// failSQL makes every statement whose SQL contains fragment fail, whichever way gorm runs it.
func failSQL(t *testing.T, db *gorm.DB, fragment string) error {
	t.Helper()
	boom := errors.New("injected failure on " + fragment)
	fail := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), fragment) {
			_ = tx.AddError(boom)
		}
	}
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("fail-row", fail))
	return boom
}

func TestReversalDatabaseFailuresAreReturned(t *testing.T) {
	ctx := context.Background()
	t.Run("the reversal insert", func(t *testing.T) {
		db := newDB(t)
		boom := failSQL(t, db, "INSERT INTO charge_reversals")
		err := run(t, db, func(ctx context.Context) error {
			_, err := repository.NewRepo(db).ReverseOrderCharges(ctx, uuid.NewString(), reversedAt)
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("reading the reversed charges", func(t *testing.T) {
		db := newDB(t)
		order := uuid.NewString()
		store(t, db, charge(order, "i1", domain.TypeRecurring))
		boom := failOn(db, "query", "charges")
		err := run(t, db, func(ctx context.Context) error {
			_, err := repository.NewRepo(db).ReverseOrderCharges(ctx, order, reversedAt)
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("reading the charges of an order", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "charges")
		_, err := repository.NewRepo(db).OrderCharges(ctx, uuid.NewString())
		assert.ErrorIs(t, err, boom)
	})
	t.Run("reading the reversals", func(t *testing.T) {
		db := newDB(t)
		order := uuid.NewString()
		c := charge(order, "i1", domain.TypeRecurring)
		store(t, db, c)
		boom := failOn(db, "query", "charge_reversals")
		repo := repository.NewRepo(db)
		_, err := repo.OrderCharges(ctx, order)
		assert.ErrorIs(t, err, boom)
		_, err = repo.GetCharge(ctx, c.ID)
		assert.ErrorIs(t, err, boom)
		_, _, err = repo.ListCharges(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
	})
}

// An upgrade from version 4 with charges in place: they survive, a reversal can then be made for
// one, a charge cannot be reversed twice or for an unknown charge, and the down migration drops
// only the reversals (docs/architecture/MIGRATIONS.md s.5 item 6).
func TestMigration5_UpgradesADatabaseWithChargesAndDownKeepsThem(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 4))
	db := openDB(t, url)
	order, id := uuid.NewString(), uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO charges (id, customer_id, order_id, item_key, offering_id, type, quantity,
		unit_minor, net_minor, tax_rate, tax_minor, gross_minor, currency, rated_at)
		VALUES (?, 'c1', ?, 'i1', 'off-1', 'recurring', 1, 1000, 1000, 0.2, 200, 1200, 'EUR', now())`, id, order).Error)

	require.NoError(t, repository.Migrate(url))

	require.NoError(t, db.Exec(`INSERT INTO charge_reversals (charge_id, order_id, reversed_at) VALUES (?, ?, now())`, id, order).Error)
	assert.Error(t, db.Exec(`INSERT INTO charge_reversals (charge_id, order_id, reversed_at) VALUES (?, ?, now())`, id, order).Error, "once per charge")
	assert.Error(t, db.Exec(`INSERT INTO charge_reversals (charge_id, order_id, reversed_at) VALUES (?, ?, now())`, uuid.NewString(), order).Error, "of a stored charge")

	require.NoError(t, repository.Steps(url, -1))
	var tables, charges int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'charge_reversals'`).Scan(&tables).Error)
	require.NoError(t, db.Table("charges").Count(&charges).Error)
	assert.Zero(t, tables)
	assert.EqualValues(t, 1, charges, "the charge stays")
}

func TestMigration5_SetsALockTimeoutAndTheDownFileSaysItIsLossy(t *testing.T) {
	up, err := os.ReadFile("migrations/000005_charge_reversals.up.sql")
	require.NoError(t, err)
	assert.Contains(t, string(up), "SET LOCAL lock_timeout = '5s';")
	down, err := os.ReadFile("migrations/000005_charge_reversals.down.sql")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(down), "-- LOSSY: "))
	assert.Contains(t, string(down), "SET LOCAL lock_timeout = '5s';")
}
