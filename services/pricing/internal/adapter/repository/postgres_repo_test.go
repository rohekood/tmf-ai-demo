package repository_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/adapter/repository"
	"tmf/services/pricing/internal/core/domain"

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
	dbURL := testDBURL()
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

func testDBURL() string { return strings.TrimSpace(dbURL) }

var errInjected = errors.New("injected db failure")

// failWhen registers a callback on db that fails every statement of the given kind whose SQL
// mentions needle. db comes from setupDB, so the callback only affects the calling test.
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
	case "delete":
		err = db.Callback().Delete().Before("gorm:delete").Register("fail:delete:"+needle, fn)
	case "raw":
		err = db.Callback().Raw().Before("gorm:raw").Register("fail:raw:"+needle, fn)
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	require.NoError(t, err)
}

var (
	t1 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 = t1.Add(time.Minute)
	t3 = t2.Add(time.Minute)
)

func TestPrices_UpsertReplacesAndGetReturnsOnlyKnownOfferings(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	o1, o2, unknown := uuid.NewString(), uuid.NewString(), uuid.NewString()

	require.NoError(t, repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: o1, Amount: 10, Currency: "EUR", UpdatedAt: t1}))
	require.NoError(t, repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: o2, Amount: 20.5, Currency: "USD", UpdatedAt: t1}))
	require.NoError(t, repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: o1, Amount: 12.34, Currency: "EUR", UpdatedAt: t2}))

	got, err := repo.GetPrices(ctx, []string{o1, o2, unknown})
	require.NoError(t, err)
	assert.Equal(t, map[string]domain.ListPrice{
		o1: {OfferingID: o1, Amount: 12.34, Currency: "EUR"},
		o2: {OfferingID: o2, Amount: 20.5, Currency: "USD"},
	}, got)
}

func TestPrices_TheTaxCategoryIsReplicatedAndReplaced(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	o1 := uuid.NewString()

	require.NoError(t, repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: o1, Amount: 10, Currency: "EUR", TaxCategory: "reduced", UpdatedAt: t1}))
	got, err := repo.GetPrices(ctx, []string{o1})
	require.NoError(t, err)
	assert.Equal(t, "reduced", got[o1].TaxCategory)

	// A newer event without a category clears it: the offering is taxed at the default again.
	require.NoError(t, repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: o1, Amount: 10, Currency: "EUR", UpdatedAt: t2}))
	got, err = repo.GetPrices(ctx, []string{o1})
	require.NoError(t, err)
	assert.Empty(t, got[o1].TaxCategory)
}

func TestPrices_TheOneTimeFeeIsReplicatedReplacedAndOrdered(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	o1 := uuid.NewString()
	fee := &domain.OneTimeFee{Amount: 99, Currency: "EUR", TaxCategory: "install"}

	require.NoError(t, repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: o1, Amount: 10, Currency: "EUR", OneTime: fee, UpdatedAt: t1}))
	got, err := repo.GetPrices(ctx, []string{o1})
	require.NoError(t, err)
	assert.Equal(t, fee, got[o1].OneTime)

	// An older event (even one without a fee) changes nothing.
	require.NoError(t, repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: o1, Amount: 10, Currency: "EUR", UpdatedAt: t1.Add(-time.Hour)}))
	got, err = repo.GetPrices(ctx, []string{o1})
	require.NoError(t, err)
	assert.Equal(t, fee, got[o1].OneTime)

	// A newer event with another fee replaces it, one without clears it.
	require.NoError(t, repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: o1, Amount: 10, Currency: "EUR", OneTime: &domain.OneTimeFee{Amount: 49.5, Currency: "USD"}, UpdatedAt: t2}))
	got, err = repo.GetPrices(ctx, []string{o1})
	require.NoError(t, err)
	assert.Equal(t, &domain.OneTimeFee{Amount: 49.5, Currency: "USD"}, got[o1].OneTime)
	require.NoError(t, repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: o1, Amount: 10, Currency: "EUR", UpdatedAt: t2.Add(time.Hour)}))
	got, err = repo.GetPrices(ctx, []string{o1})
	require.NoError(t, err)
	assert.Nil(t, got[o1].OneTime)
}

func TestPrices_Failures(t *testing.T) {
	ctx := context.Background()
	id := uuid.NewString()

	t.Run("upsert: user setting fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "set_config")
		assert.ErrorIs(t, repository.NewRepository(db).UpsertPrice(ctx, domain.ListPrice{OfferingID: id, Amount: 1, Currency: "EUR", UpdatedAt: t1}), errInjected)
	})
	t.Run("upsert: write fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "price_lookup")
		assert.ErrorIs(t, repository.NewRepository(db).UpsertPrice(ctx, domain.ListPrice{OfferingID: id, Amount: 1, Currency: "EUR", UpdatedAt: t1}), errInjected)
	})
	t.Run("upsert: not a uuid", func(t *testing.T) {
		err := repository.NewRepository(setupDB(t)).UpsertPrice(ctx, domain.ListPrice{OfferingID: "nope", Amount: 1, Currency: "EUR", UpdatedAt: t1})
		assert.Error(t, err)
	})
	t.Run("get: read fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "price_lookup")
		_, err := repository.NewRepository(db).GetPrices(ctx, []string{id})
		assert.ErrorIs(t, err, errInjected)
	})
}

func TestCustomerTiers_UpsertReplacesAndGetFindsOrNot(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	id := uuid.NewString()

	tier, found, err := repo.GetCustomerTier(ctx, id)
	require.NoError(t, err)
	assert.False(t, found)
	assert.Empty(t, tier)

	require.NoError(t, repo.UpsertCustomerTier(ctx, id, "Premium", "", t1))
	require.NoError(t, repo.UpsertCustomerTier(ctx, id, "VIP", "", t2))
	tier, found, err = repo.GetCustomerTier(ctx, id)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "VIP", tier)
}

func TestCustomerTiers_CountryIsReplicatedWithTheTier(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	id := uuid.NewString()

	country, err := repo.GetCustomerCountry(ctx, id)
	require.NoError(t, err)
	assert.Empty(t, country, "an unreplicated customer has none")

	require.NoError(t, repo.UpsertCustomerTier(ctx, id, "Premium", "EE", t2))
	country, err = repo.GetCustomerCountry(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "EE", country)

	require.NoError(t, repo.UpsertCustomerTier(ctx, id, "Premium", "LV", t1), "an older event is ignored")
	country, _ = repo.GetCustomerCountry(ctx, id)
	assert.Equal(t, "EE", country)

	require.NoError(t, repo.UpsertCustomerTier(ctx, id, "Premium", "", t3), "a newer event without an address clears it")
	country, _ = repo.GetCustomerCountry(ctx, id)
	assert.Empty(t, country)
}

func TestCustomerTiers_Failures(t *testing.T) {
	ctx := context.Background()
	id := uuid.NewString()

	t.Run("upsert fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "customer_tiers")
		assert.ErrorIs(t, repository.NewRepository(db).UpsertCustomerTier(ctx, id, "VIP", "", t1), errInjected)
	})
	t.Run("get fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "customer_tiers")
		_, _, err := repository.NewRepository(db).GetCustomerTier(ctx, id)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("country get fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "customer_tiers")
		_, err := repository.NewRepository(db).GetCustomerCountry(ctx, id)
		assert.ErrorIs(t, err, errInjected)
	})
}

// The audit trigger attributes a replica write to the acting user, or to system.pricing when the
// message carried none (docs/architecture/POSTGRES_STANDARDS.md s.5).
func TestWrites_AreAuditedToTheActingUserOrTheSystemUser(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	system, acting := uuid.NewString(), uuid.NewString()

	require.NoError(t, repo.UpsertCustomerTier(context.Background(), system, "VIP", "", t1))
	require.NoError(t, repo.UpsertCustomerTier(context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice"), acting, "VIP", "", t1))

	user := func(id string) string {
		var u string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'customer_tiers' AND new_data->>'id' = ?`, id).Scan(&u).Error)
		return u
	}
	assert.Equal(t, "system.pricing", user(system))
	assert.Equal(t, "alice", user(acting))
}

func TestSaveEvents_WritesTheOutboxRowsWithHeaders(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	a, b := uuid.NewString(), uuid.NewString()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|alice")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")

	require.NoError(t, repo.SaveEvents(ctx, []domain.OutboxEvent{
		{ID: a, Topic: "cmd.cart.price.update", Payload: []byte(`{"n":1}`), Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC()},
		{ID: b, Topic: "cmd.cart.price.update", Payload: []byte(`{"n":2}`), Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC()},
	}))

	var rows []repository.OutboxTable
	require.NoError(t, db.Where("id IN ?", []string{a, b}).Order("payload->>'n'").Find(&rows).Error)
	require.Len(t, rows, 2)
	assert.Equal(t, "PENDING", rows[0].Status)
	assert.JSONEq(t, `{"user":"auth0|alice","X-User-ID":"auth0|alice","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))
	assert.JSONEq(t, `{"n":2}`, string(rows[1].Payload))
}

func TestSaveEvents_HeadersFromTheUserKeyNeverTheToken(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	id := uuid.NewString()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUser, "bob")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), "Bearer eyJ.secret.token")

	require.NoError(t, repo.SaveEvents(ctx, []domain.OutboxEvent{{ID: id, Topic: "t", Payload: []byte(`{}`), Status: "PENDING", CreatedAt: time.Now().UTC()}}))

	var headers string
	require.NoError(t, db.Raw("SELECT COALESCE(headers::text, '') FROM outbox_events WHERE id = ?", id).Scan(&headers).Error)
	assert.JSONEq(t, `{"user":"bob","X-User-ID":"bob"}`, headers)
	assert.NotContains(t, headers, "secret")
}

func TestSaveEvents_NoHeadersWithoutUserOrCorrelationAndFailures(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	id := uuid.NewString()
	require.NoError(t, repo.SaveEvents(context.Background(), []domain.OutboxEvent{{ID: id, Topic: "t", Payload: []byte(`{}`), Status: "PENDING", CreatedAt: time.Now().UTC()}}))
	var headers string
	require.NoError(t, db.Raw("SELECT COALESCE(headers::text, '') FROM outbox_events WHERE id = ?", id).Scan(&headers).Error)
	assert.Empty(t, headers)

	failing := setupDB(t)
	failWhen(t, failing, "create", "outbox_events")
	assert.ErrorIs(t, repository.NewRepository(failing).SaveEvents(context.Background(),
		[]domain.OutboxEvent{{ID: uuid.NewString(), Topic: "t", Payload: []byte(`{}`)}}), errInjected)
}

// The outbox DAO's column default is a struct tag, which cannot reference the constant.
func TestOutboxTable_DefaultStatusEqualsThePendingConstant(t *testing.T) {
	field, ok := reflect.TypeOf(repository.OutboxTable{}).FieldByName("Status")
	require.True(t, ok)
	assert.Contains(t, field.Tag.Get("gorm"), "default:'"+domain.OutboxStatusPending+"'")
}

func priceOf(t *testing.T, repo interface {
	GetPrices(context.Context, []string) (map[string]domain.ListPrice, error)
}, id string) (domain.ListPrice, bool) {
	t.Helper()
	got, err := repo.GetPrices(context.Background(), []string{id})
	require.NoError(t, err)
	p, ok := got[id]
	return p, ok
}

// An older event (an out-of-order or late redelivery) must not overwrite newer state, and the
// same event delivered twice is a no-op.
func TestPrices_OnlyANewerEventReplacesTheRow(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	id := uuid.NewString()
	price := func(amount float64, at time.Time) domain.ListPrice {
		return domain.ListPrice{OfferingID: id, Amount: amount, Currency: "EUR", UpdatedAt: at}
	}

	require.NoError(t, repo.UpsertPrice(ctx, price(20, t2)))
	require.NoError(t, repo.UpsertPrice(ctx, price(10, t1)), "an older event is ignored without error")
	got, _ := priceOf(t, repo, id)
	assert.InDelta(t, 20, got.Amount, 1e-9, "older event overwrote the newer price")

	require.NoError(t, repo.UpsertPrice(ctx, price(99, t2)), "the same timestamp is a redelivery")
	got, _ = priceOf(t, repo, id)
	assert.InDelta(t, 20, got.Amount, 1e-9)

	require.NoError(t, repo.UpsertPrice(ctx, price(30, t3)))
	got, _ = priceOf(t, repo, id)
	assert.InDelta(t, 30, got.Amount, 1e-9)
}

func TestPrices_RemoveDeactivatesAndANewerPriceReactivates(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	id := uuid.NewString()
	price := func(amount float64, at time.Time) domain.ListPrice {
		return domain.ListPrice{OfferingID: id, Amount: amount, Currency: "EUR", UpdatedAt: at}
	}

	require.NoError(t, repo.UpsertPrice(ctx, price(20, t1)))
	require.NoError(t, repo.RemovePrice(ctx, id, t2))
	_, ok := priceOf(t, repo, id)
	assert.False(t, ok, "a removed offering must not price carts")

	require.NoError(t, repo.UpsertPrice(ctx, price(25, t1.Add(time.Second))), "an older price must not resurrect it")
	_, ok = priceOf(t, repo, id)
	assert.False(t, ok)

	require.NoError(t, repo.RemovePrice(ctx, id, t2), "redelivered removal is a no-op")
	require.NoError(t, repo.UpsertPrice(ctx, price(30, t3)))
	got, ok := priceOf(t, repo, id)
	require.True(t, ok)
	assert.InDelta(t, 30, got.Amount, 1e-9)

	require.NoError(t, repo.RemovePrice(ctx, id, t1), "an older removal is ignored")
	_, ok = priceOf(t, repo, id)
	assert.True(t, ok)
}

func TestPrices_RemoveOfAnUnknownOfferingLeavesATombstone(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	id := uuid.NewString()

	require.NoError(t, repo.RemovePrice(ctx, id, t2))
	require.NoError(t, repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: id, Amount: 5, Currency: "EUR", UpdatedAt: t1}))
	_, ok := priceOf(t, repo, id)
	assert.False(t, ok, "an update older than the delete must not create the price")
}

func TestPrices_RemoveFailure(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "create", "price_lookup")
	assert.ErrorIs(t, repository.NewRepository(db).RemovePrice(context.Background(), uuid.NewString(), t1), errInjected)
}

func TestCustomerTiers_OnlyANewerEventReplacesTheRow(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	id := uuid.NewString()

	require.NoError(t, repo.UpsertCustomerTier(ctx, id, "VIP", "", t2))
	require.NoError(t, repo.UpsertCustomerTier(ctx, id, "Standard", "", t1), "an older event is ignored without error")
	tier, _, err := repo.GetCustomerTier(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "VIP", tier, "older event overwrote the newer tier")

	require.NoError(t, repo.UpsertCustomerTier(ctx, id, "Premium", "", t2), "the same timestamp is a redelivery")
	tier, _, _ = repo.GetCustomerTier(ctx, id)
	assert.Equal(t, "VIP", tier)

	require.NoError(t, repo.UpsertCustomerTier(ctx, id, "Premium", "", t3))
	tier, _, _ = repo.GetCustomerTier(ctx, id)
	assert.Equal(t, "Premium", tier)
}

func pendingCart(customerID string, version int, offeringIDs ...string) domain.CartSession {
	c := domain.CartSession{CartID: uuid.NewString(), CustomerID: customerID, Version: version}
	for _, o := range offeringIDs {
		c.Items = append(c.Items, domain.CartItem{ID: uuid.NewString(), OfferingID: o, Quantity: 2})
	}
	return c
}

func TestPendingCarts_SaveFindDelete(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	customer, other := uuid.NewString(), uuid.NewString()
	o1, o2, o3 := uuid.NewString(), uuid.NewString(), uuid.NewString()

	a := pendingCart(customer, 3, o1, o2)
	b := pendingCart(other, 1, o3)
	require.NoError(t, repo.SavePendingCart(ctx, a))
	require.NoError(t, repo.SavePendingCart(ctx, b))

	byCustomer, err := repo.PendingCartsOfCustomer(ctx, customer)
	require.NoError(t, err)
	assert.Equal(t, []domain.CartSession{a}, byCustomer)

	byOffering, err := repo.PendingCartsWithOfferings(ctx, []string{o2, o3})
	require.NoError(t, err)
	assert.ElementsMatch(t, []domain.CartSession{a, b}, byOffering)
	none, err := repo.PendingCartsWithOfferings(ctx, []string{uuid.NewString()})
	require.NoError(t, err)
	assert.Empty(t, none)

	// A newer version replaces; an older or repeated one changes nothing.
	newer := pendingCart(customer, 4, o3)
	newer.CartID = a.CartID
	require.NoError(t, repo.SavePendingCart(ctx, newer))
	require.NoError(t, repo.SavePendingCart(ctx, a))
	got, err := repo.PendingCartsOfCustomer(ctx, customer)
	require.NoError(t, err)
	assert.Equal(t, []domain.CartSession{newer}, got)

	// Pricing version 3 must not forget version 4; pricing version 4 does.
	require.NoError(t, repo.DeletePendingCart(ctx, a.CartID, 3))
	got, _ = repo.PendingCartsOfCustomer(ctx, customer)
	assert.Len(t, got, 1)
	require.NoError(t, repo.DeletePendingCart(ctx, a.CartID, 4))
	got, _ = repo.PendingCartsOfCustomer(ctx, customer)
	assert.Empty(t, got)
}

func TestPendingCarts_PruneRemovesOnlyThoseNotWrittenSince(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	old, fresh := pendingCart(uuid.NewString(), 1, uuid.NewString()), pendingCart(uuid.NewString(), 1, uuid.NewString())
	require.NoError(t, repo.SavePendingCart(ctx, old))
	require.NoError(t, repo.SavePendingCart(ctx, fresh))
	require.NoError(t, db.Exec(`UPDATE pending_carts SET updated_at = now() - interval '40 days' WHERE cart_id = ?`, old.CartID).Error)

	removed, err := repo.PrunePendingCarts(ctx, time.Now().Add(-30*24*time.Hour))
	require.NoError(t, err)
	assert.EqualValues(t, 1, removed)
	got, _ := repo.PendingCartsOfCustomer(ctx, old.CustomerID)
	assert.Empty(t, got)
	got, _ = repo.PendingCartsOfCustomer(ctx, fresh.CustomerID)
	assert.Len(t, got, 1)

	removed, err = repo.PrunePendingCarts(ctx, time.Now().Add(-30*24*time.Hour))
	require.NoError(t, err)
	assert.Zero(t, removed)
}

func TestPendingCarts_Failures(t *testing.T) {
	ctx := context.Background()
	t.Run("save", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "pending_carts")
		assert.Error(t, repository.NewRepository(db).SavePendingCart(ctx, pendingCart(uuid.NewString(), 1, uuid.NewString())))
	})
	t.Run("delete", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "delete", "pending_carts")
		assert.Error(t, repository.NewRepository(db).DeletePendingCart(ctx, uuid.NewString(), 1))
	})
	t.Run("prune", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "delete", "pending_carts")
		_, err := repository.NewRepository(db).PrunePendingCarts(ctx, time.Now())
		assert.Error(t, err)
	})
	t.Run("read", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "pending_carts")
		repo := repository.NewRepository(db)
		_, err := repo.PendingCartsOfCustomer(ctx, uuid.NewString())
		assert.Error(t, err)
		_, err = repo.PendingCartsWithOfferings(ctx, []string{uuid.NewString()})
		assert.Error(t, err)
	})
	t.Run("unreadable items", func(t *testing.T) {
		db := setupDB(t)
		customer := uuid.NewString()
		require.NoError(t, db.Exec(`INSERT INTO pending_carts (cart_id, customer_id, version, items) VALUES (?, ?, 1, '"x"')`, uuid.NewString(), customer).Error)
		_, err := repository.NewRepository(db).PendingCartsOfCustomer(ctx, customer)
		assert.ErrorContains(t, err, "unreadable items")
	})
}

func TestCampaigns_UpsertStoresAndANewerEventReplaces(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	id, other := uuid.NewString(), uuid.NewString()
	o1, o2 := uuid.NewString(), uuid.NewString()

	require.NoError(t, repo.UpsertCampaign(ctx, domain.Campaign{ID: id, Name: "Sale", Percent: 12.5, OfferingIDs: []string{o1, o2},
		ValidFrom: t1, ValidTo: t3, UpdatedAt: t1}))
	require.NoError(t, repo.UpsertCampaign(ctx, domain.Campaign{ID: other, Name: "Open", Percent: 5, UpdatedAt: t1}))
	got := campaignOf(t, repo, id)
	assert.Equal(t, domain.Campaign{ID: id, Name: "Sale", Percent: 12.5, OfferingIDs: []string{o1, o2}, ValidFrom: t1, ValidTo: t3}, got)
	assert.Equal(t, domain.Campaign{ID: other, Name: "Open", Percent: 5, OfferingIDs: []string{}}, campaignOf(t, repo, other), "open bounds stay zero, no offerings means all")

	require.NoError(t, repo.UpsertCampaign(ctx, domain.Campaign{ID: id, Name: "Older", Percent: 1, UpdatedAt: t1}))
	assert.Equal(t, "Sale", campaignOf(t, repo, id).Name, "a repeated event changes nothing")
	require.NoError(t, repo.UpsertCampaign(ctx, domain.Campaign{ID: id, Name: "Newer", Percent: 20, UpdatedAt: t2}))
	assert.Equal(t, "Newer", campaignOf(t, repo, id).Name)
}

func campaignOf(t *testing.T, repo interface {
	GetCampaigns(context.Context) ([]domain.Campaign, error)
}, id string) domain.Campaign {
	t.Helper()
	all, err := repo.GetCampaigns(context.Background())
	require.NoError(t, err)
	for _, c := range all {
		if c.ID == id {
			return c
		}
	}
	return domain.Campaign{}
}

func TestCampaigns_RemoveLeavesATombstoneThatANewerEventLifts(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	id, never := uuid.NewString(), uuid.NewString()

	require.NoError(t, repo.UpsertCampaign(ctx, domain.Campaign{ID: id, Name: "Sale", Percent: 10, UpdatedAt: t1}))
	require.NoError(t, repo.RemoveCampaign(ctx, id, t2))
	assert.Empty(t, campaignOf(t, repo, id).ID, "a deleted campaign no longer discounts")
	require.NoError(t, repo.UpsertCampaign(ctx, domain.Campaign{ID: id, Name: "Sale", Percent: 10, UpdatedAt: t1}))
	assert.Empty(t, campaignOf(t, repo, id).ID, "an update older than the delete must not bring it back")
	require.NoError(t, repo.UpsertCampaign(ctx, domain.Campaign{ID: id, Name: "Back", Percent: 10, UpdatedAt: t3}))
	assert.Equal(t, "Back", campaignOf(t, repo, id).Name)
	require.NoError(t, repo.RemoveCampaign(ctx, id, t2))
	assert.Equal(t, "Back", campaignOf(t, repo, id).Name, "a delete older than the row is ignored")

	require.NoError(t, repo.RemoveCampaign(ctx, never, t2))
	require.NoError(t, repo.UpsertCampaign(ctx, domain.Campaign{ID: never, Name: "Late", Percent: 10, UpdatedAt: t1}))
	assert.Empty(t, campaignOf(t, repo, never).ID, "an unknown campaign's delete leaves a tombstone too")
}

func TestCampaigns_Failures(t *testing.T) {
	ctx := context.Background()
	id := uuid.NewString()
	c := domain.Campaign{ID: id, Name: "Sale", Percent: 10, UpdatedAt: t1}

	t.Run("upsert: write fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "campaigns")
		assert.ErrorIs(t, repository.NewRepository(db).UpsertCampaign(ctx, c), errInjected)
	})
	t.Run("remove: write fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "campaigns")
		assert.ErrorIs(t, repository.NewRepository(db).RemoveCampaign(ctx, id, t1), errInjected)
	})
	t.Run("get: read fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "campaigns")
		_, err := repository.NewRepository(db).GetCampaigns(ctx)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("get: unreadable offering ids", func(t *testing.T) {
		db := setupDB(t)
		require.NoError(t, db.Exec(`INSERT INTO campaigns (id, name, percent, offering_ids, source_updated_at) VALUES (?, 'x', 5, '{"a":1}', now())`, id).Error)
		_, err := repository.NewRepository(db).GetCampaigns(ctx)
		assert.ErrorContains(t, err, "unreadable offering ids")
	})
}
