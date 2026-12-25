package usecase_test

import (
	"context"
	"encoding/json"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"
	"tmf/services/shopping-cart/internal/usecase"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const extCustomer = "5f0b8e4a-0000-4000-8000-000000000001"

// With external pricing the cart never prices an item itself: it adds it unpriced, records the
// customer and publishes evt.cart.session.updated for Pricing; neither the qualification session
// nor the synced product_prices are read.
func TestAddItem_ExternalPricing(t *testing.T) {
	ctx := context.Background()

	t.Run("adds the item unpriced, waits in Pricing, records the customer and asks Pricing", func(t *testing.T) {
		repo := new(MockCartRepository)
		qual := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(repo, qual, usecase.WithExternalPricing())
		repo.On("Get", ctx, "c").Return(nil, nil)
		var saved *domain.Cart
		var events []domain.OutboxEvent
		repo.On("Save", ctx, mock.Anything, mock.Anything).Run(func(a mock.Arguments) {
			saved = a.Get(1).(*domain.Cart)
			events = a.Get(2).([]domain.OutboxEvent)
		}).Return(nil)

		// A qualification session id is carried by the command but is not read.
		require.NoError(t, uc.AddItem(ctx, "c", extCustomer, "o", "ignored-session", 2))

		require.NotNil(t, saved)
		assert.Equal(t, extCustomer, saved.CustomerID)
		assert.Equal(t, domain.CartStatusPricing, saved.Status)
		assert.Equal(t, 2, saved.Version)
		require.Len(t, saved.Items, 1)
		assert.Equal(t, 0.0, saved.Items[0].UnitAmount, "unpriced until Pricing answers")
		assert.Equal(t, 0.0, saved.TotalPriceAmount)
		repo.AssertNotCalled(t, "GetPrice", mock.Anything, mock.Anything)
		qual.AssertNotCalled(t, "GetSession", mock.Anything, mock.Anything)

		require.Len(t, events, 1)
		assert.Equal(t, rabbitmq.EvtCartSessionUpdated, events[0].Topic)
		var payload struct {
			ID         string `json:"id"`
			CustomerID string `json:"customerId"`
			Version    int    `json:"version"`
		}
		require.NoError(t, json.Unmarshal(events[0].Payload, &payload))
		assert.Equal(t, "c", payload.ID)
		assert.Equal(t, extCustomer, payload.CustomerID, "Pricing needs the customer to price the cart")
		assert.Equal(t, 2, payload.Version, "the version Pricing answers for")
	})

	t.Run("a second item clears the stale totals until the new version is priced", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient), usecase.WithExternalPricing())
		cart := &domain.Cart{ID: "c", CustomerID: extCustomer, Status: domain.CartStatusActive, Version: 2,
			TotalPriceAmount: 12.4, TotalNetAmount: 10, TotalTaxAmount: 2.4, TaxRate: 0.24,
			Items: []domain.CartItem{{ID: "i1", OfferingID: "o1", Quantity: 1, UnitAmount: 10, Currency: "EUR"}}}
		repo.On("Get", ctx, "c").Return(cart, nil)
		repo.On("Save", ctx, cart, mock.Anything).Return(nil)

		require.NoError(t, uc.AddItem(ctx, "c", "", "o2", "", 1))

		assert.Equal(t, domain.CartStatusPricing, cart.Status)
		assert.Equal(t, 3, cart.Version)
		assert.Equal(t, extCustomer, cart.CustomerID, "an add without a customer keeps the recorded one")
		assert.Equal(t, 0.0, cart.TotalPriceAmount, "a stale gross must never be paid")
		assert.Equal(t, 0.0, cart.TotalNetAmount)
		assert.Equal(t, 0.0, cart.TotalTaxAmount)
		assert.Equal(t, 0.0, cart.TaxRate)
	})

	t.Run("removing an item waits for Pricing, removing the last one leaves an Active empty cart", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient), usecase.WithExternalPricing())
		cart := &domain.Cart{ID: "c", Status: domain.CartStatusActive, Version: 2, TotalPriceAmount: 30,
			Items: []domain.CartItem{{ID: "i1", Quantity: 1, UnitAmount: 10}, {ID: "i2", Quantity: 1, UnitAmount: 20}}}
		repo.On("Get", ctx, "c").Return(cart, nil)
		repo.On("Save", ctx, cart, mock.Anything).Return(nil)

		require.NoError(t, uc.RemoveItem(ctx, "c", "i1"))
		assert.Equal(t, domain.CartStatusPricing, cart.Status)
		assert.Equal(t, 0.0, cart.TotalPriceAmount)

		require.NoError(t, uc.RemoveItem(ctx, "c", "i2"))
		assert.Equal(t, domain.CartStatusActive, cart.Status, "an empty cart has nothing to price, Pricing would never answer")
		assert.Empty(t, cart.Items)
	})
}

// The fee belongs to a priced version: when the items change the cart clears it with the other
// totals (external pricing waits for Pricing's new answer; inline pricing has no fee at all).
func TestRemoveItem_ClearsTheOneTimeFee(t *testing.T) {
	ctx := context.Background()
	for name, opts := range map[string][]usecase.Option{"external": {usecase.WithExternalPricing()}, "inline": nil} {
		t.Run(name, func(t *testing.T) {
			repo := new(MockCartRepository)
			uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient), opts...)
			cart := &domain.Cart{ID: "c", Status: domain.CartStatusActive, Version: 2,
				OneTimeAmount: 217.8, OneTimeNetAmount: 198, OneTimeTaxAmount: 19.8, OneTimeTaxRate: 0.1,
				Items: []domain.CartItem{
					{ID: "i1", Quantity: 1, UnitAmount: 10, OneTimeUnitAmount: 99, OneTimeNetAmount: 99, OneTimeTaxAmount: 9.9, OneTimeTaxRate: 0.1},
					{ID: "i2", Quantity: 1, UnitAmount: 20, OneTimeUnitAmount: 99, OneTimeNetAmount: 99, OneTimeTaxAmount: 9.9, OneTimeTaxRate: 0.1}}}
			repo.On("Get", ctx, "c").Return(cart, nil)
			repo.On("Save", ctx, cart, mock.Anything).Return(nil)

			require.NoError(t, uc.RemoveItem(ctx, "c", "i1"))

			assert.Zero(t, cart.OneTimeAmount)
			assert.Zero(t, cart.OneTimeNetAmount)
			assert.Zero(t, cart.OneTimeTaxAmount)
			assert.Zero(t, cart.OneTimeTaxRate)
			assert.Zero(t, cart.Items[0].OneTimeUnitAmount)
			assert.Zero(t, cart.Items[0].OneTimeNetAmount)
		})
	}
}

// Inline pricing (the default, no Pricing service) keeps pricing as before; the tax columns say
// there is no tax, and the customer is recorded all the same (additive).
func TestAddItem_InlinePricingRecordsCustomerAndNoTax(t *testing.T) {
	ctx := context.Background()
	repo := new(MockCartRepository)
	uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
	repo.On("GetPrice", ctx, "o").Return(&domain.ProductPrice{UnitAmount: 12.5, Currency: "EUR"}, nil)
	repo.On("Get", ctx, "c").Return(nil, nil)
	repo.On("Save", ctx, mock.MatchedBy(func(c *domain.Cart) bool {
		return c.CustomerID == extCustomer && c.Status == domain.CartStatusActive &&
			c.TotalPriceAmount == 25 && c.TotalNetAmount == 25 && c.TotalTaxAmount == 0 && c.TaxRate == 0
	}), mock.Anything).Return(nil)

	require.NoError(t, uc.AddItem(ctx, "c", extCustomer, "o", "", 2))
	repo.AssertExpectations(t)
}

// Pricing's answer for the cart's current version prices it and signals it is ready.
func TestUpdatePrice_StoresGrossNetTaxAndSignalsPriced(t *testing.T) {
	ctx := context.Background()
	repo := new(MockCartRepository)
	uc := usecase.NewUpdatePriceUseCase(repo)
	cart := &domain.Cart{ID: "c", Status: domain.CartStatusPricing, Version: 3,
		Items: []domain.CartItem{{ID: "i1", Quantity: 1}}}
	repo.On("Get", ctx, "c").Return(cart, nil)
	var events []domain.OutboxEvent
	repo.On("Save", ctx, cart, mock.Anything).Run(func(a mock.Arguments) { events = a.Get(2).([]domain.OutboxEvent) }).Return(nil)

	require.NoError(t, uc.UpdatePrice(ctx, ports.UpdateCartPriceCommand{
		CartID: "c", ForVersion: 3, Total: 12.4, Net: 10, Tax: 2.4, TaxRate: 0.24, Currency: "EUR",
		Items: []ports.ItemPriceDTO{{ItemID: "i1", UnitAmount: 10, Currency: "EUR"}},
	}))

	assert.Equal(t, domain.CartStatusActive, cart.Status)
	assert.Equal(t, 12.4, cart.TotalPriceAmount, "the gross is what the customer pays")
	assert.Equal(t, 10.0, cart.TotalNetAmount)
	assert.Equal(t, 2.4, cart.TotalTaxAmount)
	assert.Equal(t, 0.24, cart.TaxRate)
	require.Len(t, events, 1)
	assert.Equal(t, rabbitmq.EvtCartSessionPriced, events[0].Topic)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(events[0].Payload, &payload))
	assert.Equal(t, 12.4, payload["totalPriceAmount"])
	assert.Equal(t, 10.0, payload["totalNetAmount"])
	assert.Equal(t, 2.4, payload["totalTaxAmount"])
	assert.Equal(t, 0.24, payload["taxRate"])
}

// An answer for an older version is dropped: the cart stays waiting for the newer one.
func TestUpdatePrice_StaleAnswerKeepsTheCartWaiting(t *testing.T) {
	ctx := context.Background()
	repo := new(MockCartRepository)
	uc := usecase.NewUpdatePriceUseCase(repo)
	cart := &domain.Cart{ID: "c", Status: domain.CartStatusPricing, Version: 4}
	repo.On("Get", ctx, "c").Return(cart, nil)

	require.NoError(t, uc.UpdatePrice(ctx, ports.UpdateCartPriceCommand{CartID: "c", ForVersion: 3, Total: 99, Net: 99}))

	assert.Equal(t, domain.CartStatusPricing, cart.Status)
	assert.Equal(t, 0.0, cart.TotalPriceAmount)
	repo.AssertNotCalled(t, "Save", mock.Anything, mock.Anything, mock.Anything)
}

// Rollback safety: a cart left in Pricing by a run with external pricing recovers inline on the
// next add or remove; a Closed cart keeps its status.
func TestInlinePricing_RecoversACartLeftInPricing(t *testing.T) {
	ctx := context.Background()
	newCart := func(status string) *domain.Cart {
		return &domain.Cart{ID: "c", Status: status, Version: 2,
			Items: []domain.CartItem{{ID: "i1", OfferingID: "o1", Quantity: 1, UnitAmount: 10, Currency: "EUR"}, {ID: "i2", OfferingID: "o2", Quantity: 1, UnitAmount: 5, Currency: "EUR"}}}
	}

	t.Run("an add recovers Pricing to Active", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
		cart := newCart(domain.CartStatusPricing)
		repo.On("GetPrice", ctx, "o").Return(&domain.ProductPrice{UnitAmount: 1, Currency: "EUR"}, nil)
		repo.On("Get", ctx, "c").Return(cart, nil)
		repo.On("Save", ctx, cart, mock.Anything).Return(nil)
		require.NoError(t, uc.AddItem(ctx, "c", "", "o", "", 1))
		assert.Equal(t, domain.CartStatusActive, cart.Status)
		assert.Equal(t, 16.0, cart.TotalPriceAmount)
	})

	t.Run("a remove recovers Pricing to Active", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
		cart := newCart(domain.CartStatusPricing)
		repo.On("Get", ctx, "c").Return(cart, nil)
		repo.On("Save", ctx, cart, mock.Anything).Return(nil)
		require.NoError(t, uc.RemoveItem(ctx, "c", "i1"))
		assert.Equal(t, domain.CartStatusActive, cart.Status)
		assert.Equal(t, 5.0, cart.TotalPriceAmount)
	})

	t.Run("a Closed cart keeps its status", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
		cart := newCart(domain.CartStatusClosed)
		repo.On("Get", ctx, "c").Return(cart, nil)
		repo.On("Save", ctx, cart, mock.Anything).Return(nil)
		require.NoError(t, uc.RemoveItem(ctx, "c", "i1"))
		assert.Equal(t, domain.CartStatusClosed, cart.Status)
	})
}

// An emptied cart (Active at 0) is not waiting for Pricing: a late answer for the pre-removal
// version is dropped and cannot resurrect totals or items.
func TestUpdatePrice_LateAnswerForAnEmptiedCartIsDropped(t *testing.T) {
	ctx := context.Background()
	repo := new(MockCartRepository)
	manage := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient), usecase.WithExternalPricing())
	cart := &domain.Cart{ID: "c", Status: domain.CartStatusPricing, Version: 2,
		Items: []domain.CartItem{{ID: "i1", Quantity: 1}}}
	repo.On("Get", ctx, "c").Return(cart, nil)
	repo.On("Save", ctx, cart, mock.Anything).Return(nil).Once()
	require.NoError(t, manage.RemoveItem(ctx, "c", "i1"))
	require.Equal(t, 3, cart.Version)
	require.Equal(t, domain.CartStatusActive, cart.Status)

	update := usecase.NewUpdatePriceUseCase(repo)
	require.NoError(t, update.UpdatePrice(ctx, ports.UpdateCartPriceCommand{CartID: "c", ForVersion: 2, Total: 12.4, Net: 10, Tax: 2.4}))

	assert.Equal(t, domain.CartStatusActive, cart.Status)
	assert.Equal(t, 0.0, cart.TotalPriceAmount)
	assert.Empty(t, cart.Items)
	repo.AssertNumberOfCalls(t, "Save", 1)
}
