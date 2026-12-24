package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/quote/internal/adapter/repository"
	"tmf/services/quote/internal/core/domain"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// setupDB migrates the test database and returns a handle whose pool is closed with the test.
func setupDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbURL := strings.TrimSpace(dbURL)
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", dbURL)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	_ = m.Up()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

var errInjected = errors.New("injected db failure")

// failWhen registers a callback on db that fails every statement of the given kind that touches
// needle. db comes from setupDB, so the callback only affects the calling test.
func failWhen(t *testing.T, db *gorm.DB, kind, needle string) {
	t.Helper()
	fn := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), needle) || tx.Statement.Table == needle {
			_ = tx.AddError(errInjected)
		}
	}
	var err error
	switch kind {
	case "create":
		err = db.Callback().Create().Before("gorm:create").Register("fail:create:"+needle, fn)
	case "query":
		err = db.Callback().Query().Before("gorm:query").Register("fail:query:"+needle, fn)
	case "update":
		err = db.Callback().Update().Before("gorm:update").Register("fail:update:"+needle, fn)
	case "raw":
		err = db.Callback().Raw().Before("gorm:raw").Register("fail:raw:"+needle, fn)
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	require.NoError(t, err)
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func newCart(id string, version int, gross float64) domain.PricedCart {
	return domain.PricedCart{
		CartID: id, CustomerID: "cust-1", Version: version,
		Items:  []domain.Item{{ID: "i1", OfferingID: "off-1", Quantity: 2, UnitAmount: 15.99, Currency: "EUR"}},
		Totals: domain.Totals{Net: 31.98, Tax: 7.68, Gross: gross, TaxRate: 0.24, Currency: "EUR"},
	}
}

func newQuote(customer string, at time.Time) domain.Quote {
	q, err := domain.NewQuote(uuid.NewString(), newCart("cart-"+uuid.NewString(), 3, 39.66), at, 24*time.Hour)
	if err != nil {
		panic(err)
	}
	q.CustomerID = customer
	return q
}

func TestPricedCart_StoresAndReadsBack(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	cart := newCart("cart-"+uuid.NewString(), 2, 39.66)
	require.NoError(t, repo.UpsertPricedCart(context.Background(), cart))

	got, err := repo.GetPricedCart(context.Background(), cart.CartID)

	require.NoError(t, err)
	assert.Equal(t, cart, got)
}

func TestPricedCart_ANewerVersionReplacesAnOlderOneNotTheOtherWayRound(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	id := "cart-" + uuid.NewString()
	require.NoError(t, repo.UpsertPricedCart(ctx, newCart(id, 2, 39.66)))

	require.NoError(t, repo.UpsertPricedCart(ctx, newCart(id, 3, 50)))
	got, err := repo.GetPricedCart(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 3, got.Version)
	assert.InDelta(t, 50, got.Totals.Gross, 0.001)

	require.NoError(t, repo.UpsertPricedCart(ctx, newCart(id, 2, 39.66)), "an older redelivery is a no-op, not a failure")
	got, err = repo.GetPricedCart(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 3, got.Version)

	require.NoError(t, repo.UpsertPricedCart(ctx, newCart(id, 3, 60)), "the same version is replaced (idempotent redelivery)")
	got, err = repo.GetPricedCart(ctx, id)
	require.NoError(t, err)
	assert.InDelta(t, 60, got.Totals.Gross, 0.001)
}

func TestPricedCart_WithoutItems(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	cart := newCart("cart-"+uuid.NewString(), 1, 0)
	cart.Items = nil
	require.NoError(t, repo.UpsertPricedCart(context.Background(), cart))

	got, err := repo.GetPricedCart(context.Background(), cart.CartID)

	require.NoError(t, err)
	assert.Empty(t, got.Items)
}

func TestPricedCart_Failures(t *testing.T) {
	ctx := context.Background()
	repo := repository.NewRepository(setupDB(t))
	_, err := repo.GetPricedCart(ctx, "no-such-cart")
	assert.ErrorIs(t, err, domain.ErrCartNotPriced)

	db := setupDB(t)
	failWhen(t, db, "create", "priced_carts")
	assert.ErrorIs(t, repository.NewRepository(db).UpsertPricedCart(ctx, newCart("c", 1, 1)), errInjected)

	db = setupDB(t)
	failWhen(t, db, "query", "priced_carts")
	_, err = repository.NewRepository(db).GetPricedCart(ctx, "c")
	assert.ErrorIs(t, err, errInjected)
	assert.NotErrorIs(t, err, domain.ErrCartNotPriced)

	// A row whose items are not a JSON array cannot be read back.
	db = setupDB(t)
	id := "cart-" + uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO priced_carts (cart_id, version, items, net_amount, tax_amount, gross_amount, tax_rate)
		VALUES (?, 1, '{}', 0, 0, 0, 0)`, id).Error)
	_, err = repository.NewRepository(db).GetPricedCart(ctx, id)
	assert.ErrorContains(t, err, "decode stored items")
}

func TestQuote_StoresAndReadsBack(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	q := newQuote("cust-"+uuid.NewString(), t0)
	require.NoError(t, repo.CreateQuote(context.Background(), q))

	got, err := repo.GetQuote(context.Background(), q.ID)

	require.NoError(t, err)
	assert.Equal(t, q.ID, got.ID)
	assert.Equal(t, q.CartID, got.CartID)
	assert.Equal(t, 3, got.CartVersion)
	assert.Equal(t, q.CustomerID, got.CustomerID)
	assert.Equal(t, domain.StateApproved, got.State)
	assert.Equal(t, q.Items, got.Items)
	assert.Equal(t, q.Totals, got.Totals)
	assert.WithinDuration(t, t0, got.CreatedAt, time.Second)
	assert.WithinDuration(t, t0.Add(24*time.Hour), got.ValidUntil, time.Second)
	assert.Nil(t, got.AcceptedAt)
}

func TestMarkAccepted_IsIdempotentAndKeepsTheFirstAcceptance(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	q := newQuote("c", t0)
	require.NoError(t, repo.CreateQuote(ctx, q))

	require.NoError(t, repo.MarkAccepted(ctx, q.ID, t0.Add(time.Hour)))
	require.NoError(t, repo.MarkAccepted(ctx, q.ID, t0.Add(2*time.Hour)))

	got, err := repo.GetQuote(ctx, q.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateAccepted, got.State)
	require.NotNil(t, got.AcceptedAt)
	assert.WithinDuration(t, t0.Add(time.Hour), *got.AcceptedAt, time.Second)

	assert.NoError(t, repo.MarkAccepted(ctx, uuid.NewString(), t0), "an unknown quote is not an error")
}

func TestQuote_WritesAuditTheActingUser(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	q := newQuote("c", t0)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, repo.CreateQuote(ctx, q))
	require.NoError(t, repo.MarkAccepted(ctx, q.ID, t0))
	q2 := newQuote("c", t0)
	require.NoError(t, repo.CreateQuote(context.Background(), q2))

	var user string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE action = 'U' AND new_data->>'id' = ?", q.ID).Scan(&user).Error)
	assert.Equal(t, "alice", user)
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = ?", q2.ID).Scan(&user).Error)
	assert.Equal(t, "system.quote", user)
}

func TestQuote_WriteFailures(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct{ kind, needle string }{
		"set_config": {"raw", "set_config"},
		"insert":     {"create", "quotes"},
	} {
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, tc.kind, tc.needle)
			assert.ErrorIs(t, repository.NewRepository(db).CreateQuote(ctx, newQuote("c", t0)), errInjected)
		})
	}
	t.Run("accept", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "update", "quotes")
		assert.ErrorIs(t, repository.NewRepository(db).MarkAccepted(ctx, uuid.NewString(), t0), errInjected)
	})
}

func TestGetQuote(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)

	_, err := repo.GetQuote(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	id := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO quotes (id, cart_id, cart_version, state, items, net_amount, tax_amount, gross_amount, tax_rate, valid_until)
		VALUES (?, 'c', 1, 'approved', '{}', 0, 0, 0, 0, now())`, id).Error)
	t.Cleanup(func() { _ = db.Exec("DELETE FROM quotes WHERE id = ?", id).Error }) // the database is shared: keep list tests clean
	_, err = repo.GetQuote(context.Background(), id)
	assert.ErrorContains(t, err, "decode stored items")

	failWhen(t, db, "query", "quotes")
	_, err = repo.GetQuote(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, errInjected)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}

func TestListQuotes_FiltersByCustomerNewestFirstAndPages(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	mine, other := "cust-"+uuid.NewString(), "cust-"+uuid.NewString()
	old, mid, recent := newQuote(mine, t0), newQuote(mine, t0.Add(time.Hour)), newQuote(mine, t0.Add(2*time.Hour))
	for _, q := range []domain.Quote{old, recent, mid, newQuote(other, t0)} {
		require.NoError(t, repo.CreateQuote(ctx, q))
	}

	got, err := repo.ListQuotes(ctx, mine, 0, 10)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, []string{recent.ID, mid.ID, old.ID}, []string{got[0].ID, got[1].ID, got[2].ID})

	got, err = repo.ListQuotes(ctx, mine, 1, 1)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, mid.ID, got[0].ID)

	all, err := repo.ListQuotes(ctx, "", 0, 500)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(all), 4, "no customer filter lists everybody's quotes")
}

func TestListQuotes_Failures(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "query", "quotes")
	_, err := repository.NewRepository(db).ListQuotes(context.Background(), "", 0, 10)
	assert.ErrorIs(t, err, errInjected)

	db = setupDB(t)
	id := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO quotes (id, cart_id, cart_version, customer_id, state, items, net_amount, tax_amount, gross_amount, tax_rate, valid_until)
		VALUES (?, 'c', 1, ?, 'approved', '{}', 0, 0, 0, 0, now())`, id, "bad-"+id).Error)
	t.Cleanup(func() { _ = db.Exec("DELETE FROM quotes WHERE id = ?", id).Error })
	_, err = repository.NewRepository(db).ListQuotes(context.Background(), "bad-"+id, 0, 10)
	assert.ErrorContains(t, err, "decode stored items")
}
