package repository_test

import (
	"context"
	"os"
	"testing"
	"time"

	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/core/domain"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func setupDB(t *testing.T) *gorm.DB {
	dbURL := os.Getenv("DB_URL")
	if dbURL == "" {
		dbURL = "postgres://backstage:backstage@localhost:5432/backstage?sslmode=disable"
	}

	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", dbURL)
	require.NoError(t, err)
	_ = m.Up()
	// migrate holds its own connection; leaving it open exhausts max_connections under -count=N.
	t.Cleanup(func() { _, _ = m.Close() })

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	// Close the pool when the test ends: every test opens its own, and leaked pools exhaust
	// the server's connections ("too many clients already", 53300) under -count=N.
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func TestPostgresRepo_SaveAndGet(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	ctx := context.Background()

	t.Run("Should save and get cart successfully", func(t *testing.T) {
		cartID := uuid.New().String()
		offeringID := uuid.New().String()
		customerID := uuid.New().String()

		cart := &domain.Cart{
			ID:                 cartID,
			CustomerID:         customerID,
			Status:             domain.CartStatusActive,
			TotalPriceAmount:   100.0,
			TotalPriceCurrency: "USD",
			Version:            1,
			CreatedAt:          time.Now().UTC().Truncate(time.Microsecond),
			UpdatedAt:          time.Now().UTC().Truncate(time.Microsecond),
			Items: []domain.CartItem{
				{
					ID:         uuid.New().String(),
					CartID:     cartID,
					OfferingID: offeringID,
					Quantity:   2,
					UnitAmount: 50.0,
					Currency:   "USD",
				},
			},
		}

		events := []domain.OutboxEvent{
			{
				ID:        uuid.New().String(),
				Topic:     "test-topic",
				Payload:   []byte(`{"foo":"bar"}`),
				Status:    "PENDING",
				CreatedAt: time.Now().UTC(),
			},
		}

		err := repo.Save(ctx, cart, events)
		assert.NoError(t, err)

		retrieved, err := repo.Get(ctx, cartID)
		assert.NoError(t, err)
		assert.NotNil(t, retrieved)
		if retrieved != nil {
			assert.Equal(t, cartID, retrieved.ID)
			assert.Len(t, retrieved.Items, 1)
			if len(retrieved.Items) > 0 {
				assert.Equal(t, 2, retrieved.Items[0].Quantity)
				assert.Equal(t, offeringID, retrieved.Items[0].OfferingID)
			}
		}
	})

	t.Run("Should return nil when cart not found", func(t *testing.T) {
		retrieved, err := repo.Get(ctx, uuid.New().String())
		assert.NoError(t, err)
		assert.Nil(t, retrieved)
	})
}

func TestPostgresRepo_UpsertAndGetPrice(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	ctx := context.Background()

	t.Run("Should upsert and get price", func(t *testing.T) {
		offeringID := uuid.New().String()
		price := &domain.ProductPrice{
			ID:         offeringID,
			UnitAmount: 99.99,
			Currency:   "EUR",
			UpdatedAt:  time.Now().UTC().Truncate(time.Microsecond),
		}

		err := repo.UpsertPrice(ctx, price)
		assert.NoError(t, err)

		price.UnitAmount = 89.99
		err = repo.UpsertPrice(ctx, price)
		assert.NoError(t, err)

		retrieved, err := repo.GetPrice(ctx, offeringID)
		assert.NoError(t, err)
		assert.NotNil(t, retrieved)
		if retrieved != nil {
			assert.Equal(t, offeringID, retrieved.ID)
			assert.Equal(t, 89.99, retrieved.UnitAmount)
		}
	})

	t.Run("Should return nil when price not found", func(t *testing.T) {
		retrieved, err := repo.GetPrice(ctx, uuid.New().String())
		assert.NoError(t, err)
		assert.Nil(t, retrieved)
	})
}

func TestPostgresRepo_SaveError(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)

	ctx := context.Background()
	cart := &domain.Cart{
		ID:         "invalid-uuid",
		CustomerID: "cust-1",
		Status:     domain.CartStatusActive,
	}

	err := repo.Save(ctx, cart, nil)
	assert.Error(t, err)
}

func TestPostgresRepo_UpsertPriceError(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)

	ctx := context.Background()
	price := &domain.ProductPrice{
		ID:         "invalid-uuid",
		UnitAmount: 99.99,
		Currency:   "EUR",
	}

	err := repo.UpsertPrice(ctx, price)
	assert.Error(t, err)
}

// The gross total, its net and tax parts, the rate and the customer survive a save and a get
// (migration 000004 adds the net/tax/rate columns).
func TestPostgresRepo_NetTaxRateRoundTrip(t *testing.T) {
	repo := repository.NewCartRepository(setupDB(t))
	ctx := context.Background()
	cart := &domain.Cart{
		ID: uuid.New().String(), CustomerID: uuid.New().String(), Status: domain.CartStatusPricing, Version: 2,
		TotalPriceAmount: 12.4, TotalNetAmount: 10, TotalTaxAmount: 2.4, TaxRate: 0.24, TotalPriceCurrency: "EUR",
		ValidForEnd: time.Now().UTC().Add(time.Hour),
	}
	require.NoError(t, repo.Save(ctx, cart, nil))

	got, err := repo.Get(ctx, cart.ID)

	require.NoError(t, err)
	assert.Equal(t, 12.4, got.TotalPriceAmount)
	assert.Equal(t, 10.0, got.TotalNetAmount)
	assert.Equal(t, 2.4, got.TotalTaxAmount)
	assert.Equal(t, 0.24, got.TaxRate)
	assert.Equal(t, cart.CustomerID, got.CustomerID)
	assert.Equal(t, domain.CartStatusPricing, got.Status)
}

// The one-time fee (cart total and per item) survives a save and a get (migration 000005); a cart
// saved again without a fee reads back without one.
func TestPostgresRepo_OneTimeFeeRoundTrip(t *testing.T) {
	repo := repository.NewCartRepository(setupDB(t))
	ctx := context.Background()
	cartID, itemID := uuid.New().String(), uuid.New().String()
	cart := &domain.Cart{
		ID: cartID, Status: domain.CartStatusActive, Version: 3,
		TotalPriceAmount: 99.2, TotalNetAmount: 80, TotalTaxAmount: 19.2, TaxRate: 0.24, TotalPriceCurrency: "EUR",
		OneTimeAmount: 217.8, OneTimeNetAmount: 198, OneTimeTaxAmount: 19.8, OneTimeTaxRate: 0.1,
		ValidForEnd: time.Now().UTC().Add(time.Hour),
		Items: []domain.CartItem{{ID: itemID, CartID: cartID, OfferingID: uuid.New().String(), Quantity: 2, UnitAmount: 40, Currency: "EUR", TaxRate: fp(0.24),
			OneTimeUnitAmount: 99, OneTimeTaxRate: 0.1, OneTimeNetAmount: 198, OneTimeTaxAmount: 19.8}},
	}
	require.NoError(t, repo.Save(ctx, cart, nil))

	got, err := repo.Get(ctx, cartID)
	require.NoError(t, err)
	assert.Equal(t, 217.8, got.OneTimeAmount)
	assert.Equal(t, 198.0, got.OneTimeNetAmount)
	assert.Equal(t, 19.8, got.OneTimeTaxAmount)
	assert.Equal(t, 0.1, got.OneTimeTaxRate)
	assert.Equal(t, fp(0.24), got.Items[0].TaxRate)
	assert.Equal(t, 99.0, got.Items[0].OneTimeUnitAmount)
	assert.Equal(t, 0.1, got.Items[0].OneTimeTaxRate)
	assert.Equal(t, 198.0, got.Items[0].OneTimeNetAmount)
	assert.Equal(t, 19.8, got.Items[0].OneTimeTaxAmount)

	cart.OneTimeAmount, cart.OneTimeNetAmount, cart.OneTimeTaxAmount, cart.OneTimeTaxRate = 0, 0, 0, 0
	cart.Items[0].OneTimeUnitAmount, cart.Items[0].OneTimeNetAmount, cart.Items[0].OneTimeTaxAmount, cart.Items[0].OneTimeTaxRate = 0, 0, 0, 0
	require.NoError(t, repo.Save(ctx, cart, nil))
	got, err = repo.Get(ctx, cartID)
	require.NoError(t, err)
	assert.Zero(t, got.OneTimeAmount)
	assert.Zero(t, got.Items[0].OneTimeUnitAmount)
}

// The priceAlteration list of an item survives a save and a get (migration 000011); an item saved
// again without discounts reads back without alterations.
func TestPostgresRepo_PriceAlterationRoundTrip(t *testing.T) {
	repo := repository.NewCartRepository(setupDB(t))
	ctx := context.Background()
	cartID, itemID := uuid.New().String(), uuid.New().String()
	want := []domain.PriceAlteration{domain.NewPriceAlteration("VIP tier discount", -4, "EUR"), domain.NewPriceAlteration("Summer", -1.01, "EUR")}
	cart := &domain.Cart{
		ID: cartID, Status: domain.CartStatusActive, Version: 1, TotalPriceCurrency: "EUR",
		ValidForEnd: time.Now().UTC().Add(time.Hour),
		Items:       []domain.CartItem{{ID: itemID, CartID: cartID, OfferingID: uuid.New().String(), Quantity: 1, UnitAmount: 35, Currency: "EUR", PriceAlterations: want}},
	}
	require.NoError(t, repo.Save(ctx, cart, nil))

	got, err := repo.Get(ctx, cartID)
	require.NoError(t, err)
	assert.Equal(t, want, got.Items[0].PriceAlterations)

	cart.Items[0].PriceAlterations = nil
	require.NoError(t, repo.Save(ctx, cart, nil))
	got, err = repo.Get(ctx, cartID)
	require.NoError(t, err)
	assert.Empty(t, got.Items[0].PriceAlterations)
}

// The per-item VAT rate is nullable (migration 000006): an unknown rate (Pricing sent none, or a
// row priced before the column) is stored as NULL, never 0, and a real 0% rate as 0.
func TestPostgresRepo_ItemTaxRateNullable(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	ctx := context.Background()
	cartID, unknownID, zeroID := uuid.New().String(), uuid.New().String(), uuid.New().String()
	cart := &domain.Cart{
		ID: cartID, Status: domain.CartStatusActive, Version: 1, TotalPriceCurrency: "EUR",
		ValidForEnd: time.Now().UTC().Add(time.Hour),
		Items: []domain.CartItem{
			{ID: unknownID, CartID: cartID, OfferingID: uuid.New().String(), Quantity: 1, UnitAmount: 40, Currency: "EUR"},
			{ID: zeroID, CartID: cartID, OfferingID: uuid.New().String(), Quantity: 1, UnitAmount: 40, Currency: "EUR", TaxRate: fp(0)},
		},
	}
	require.NoError(t, repo.Save(ctx, cart, nil))

	var nulls int
	require.NoError(t, db.Raw("SELECT count(*) FROM cart_items WHERE cart_id = ? AND tax_rate IS NULL", cartID).Scan(&nulls).Error)
	assert.Equal(t, 1, nulls, "only the unknown rate is NULL")

	got, err := repo.Get(ctx, cartID)
	require.NoError(t, err)
	byID := map[string]domain.CartItem{}
	for _, it := range got.Items {
		byID[it.ID] = it
	}
	assert.Nil(t, byID[unknownID].TaxRate)
	require.NotNil(t, byID[zeroID].TaxRate)
	assert.Equal(t, 0.0, *byID[zeroID].TaxRate)
}
