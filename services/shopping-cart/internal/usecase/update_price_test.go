package usecase_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"
	"tmf/services/shopping-cart/internal/usecase"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestUpdatePriceUseCase_UpdatePrice(t *testing.T) {
	ctx := context.Background()

	t.Run("Should update price successfully", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewUpdatePriceUseCase(mockRepo)

		cmd := ports.UpdateCartPriceCommand{
			CartID:     "cart-1",
			ForVersion: 1,
			Total:      100.0,
			Currency:   "USD",
			Items: []ports.ItemPriceDTO{
				{ItemID: "item-1", UnitAmount: 50.0, Currency: "USD"},
				{ItemID: "item-2", UnitAmount: 50.0, Currency: "USD"},
			},
		}

		cart := &domain.Cart{
			ID:      "cart-1",
			Version: 1,
			Items: []domain.CartItem{
				{ID: "item-1", UnitAmount: 0.0, Currency: ""},
			},
		}

		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)
		mockRepo.On("Save", ctx, cart, mock.AnythingOfType("[]domain.OutboxEvent")).Return(nil)

		err := uc.UpdatePrice(ctx, cmd)

		assert.NoError(t, err)
		assert.Equal(t, 50.0, cart.Items[0].UnitAmount)
		assert.Equal(t, "USD", cart.Items[0].Currency)
		assert.Equal(t, 100.0, cart.TotalPriceAmount)
		assert.Equal(t, "USD", cart.TotalPriceCurrency)
		assert.Equal(t, domain.CartStatusActive, cart.Status)
		mockRepo.AssertExpectations(t)
	})

	t.Run("stores the one-time fee next to the recurring price", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewUpdatePriceUseCase(mockRepo)
		cmd := ports.UpdateCartPriceCommand{
			CartID: "cart-1", ForVersion: 1,
			Total: 99.2, Net: 80, Tax: 19.2, TaxRate: 0.24, Currency: "EUR",
			Items: []ports.ItemPriceDTO{
				{ItemID: "item-1", UnitAmount: 40, Currency: "EUR", TaxRate: fp(0.24),
					OneTime: &ports.OneTimeItemPrice{UnitAmount: 99, TaxRate: 0.1, NetAmount: 198, TaxAmount: 19.8}},
				{ItemID: "item-2", UnitAmount: 0, Currency: "EUR"},
			},
			OneTime: &ports.OneTimeTotal{Total: 217.8, Net: 198, Tax: 19.8, TaxRate: 0.1},
		}
		cart := &domain.Cart{ID: "cart-1", Version: 1, Items: []domain.CartItem{{ID: "item-1"}, {ID: "item-2", OneTimeUnitAmount: 5}}}
		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)
		var published []domain.OutboxEvent
		mockRepo.On("Save", ctx, cart, mock.AnythingOfType("[]domain.OutboxEvent")).
			Run(func(a mock.Arguments) { published = a.Get(2).([]domain.OutboxEvent) }).Return(nil)

		require.NoError(t, uc.UpdatePrice(ctx, cmd))

		assert.Equal(t, 99.2, cart.TotalPriceAmount, "recurring total unchanged by the fee")
		assert.Equal(t, 80.0, cart.TotalNetAmount)
		assert.Equal(t, 217.8, cart.OneTimeAmount)
		assert.Equal(t, 198.0, cart.OneTimeNetAmount)
		assert.Equal(t, 19.8, cart.OneTimeTaxAmount)
		assert.Equal(t, 0.1, cart.OneTimeTaxRate)
		assert.Equal(t, fp(0.24), cart.Items[0].TaxRate, "the recurring VAT rate Pricing answered is kept on the item")
		assert.Equal(t, 99.0, cart.Items[0].OneTimeUnitAmount)
		assert.Equal(t, 0.1, cart.Items[0].OneTimeTaxRate)
		assert.Equal(t, 198.0, cart.Items[0].OneTimeNetAmount)
		assert.Equal(t, 19.8, cart.Items[0].OneTimeTaxAmount)
		assert.Zero(t, cart.Items[1].OneTimeUnitAmount, "an item priced without a fee loses the old one")

		require.Len(t, published, 1)
		var evt map[string]any
		require.NoError(t, json.Unmarshal(published[0].Payload, &evt))
		totals := evt["cartTotalPrice"].([]any)
		require.Len(t, totals, 2)
		assert.Equal(t, "oneTime", totals[1].(map[string]any)["priceType"])
	})

	t.Run("maps Pricing's discounts to priceAlteration of the recurring price and replaces them on a reprice", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewUpdatePriceUseCase(mockRepo)
		cart := &domain.Cart{ID: "cart-1", Version: 1, Items: []domain.CartItem{{ID: "item-1"}, {ID: "item-2"}}}
		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)
		var published []domain.OutboxEvent
		mockRepo.On("Save", ctx, cart, mock.AnythingOfType("[]domain.OutboxEvent")).
			Run(func(a mock.Arguments) { published = a.Get(2).([]domain.OutboxEvent) }).Return(nil)
		cmd := ports.UpdateCartPriceCommand{CartID: "cart-1", ForVersion: 1, Currency: "EUR", Items: []ports.ItemPriceDTO{
			{ItemID: "item-1", UnitAmount: 35, Currency: "EUR", Discounts: []ports.DiscountDTO{{Name: "VIP", Amount: -4}, {Name: "Summer", Amount: -1.01}}},
			{ItemID: "item-2", UnitAmount: 5, Currency: "EUR"},
		}}

		require.NoError(t, uc.UpdatePrice(ctx, cmd))

		assert.Equal(t, []domain.PriceAlteration{
			domain.NewPriceAlteration("VIP", -4, "EUR"), domain.NewPriceAlteration("Summer", -1.01, "EUR"),
		}, cart.Items[0].PriceAlterations)
		assert.Empty(t, cart.Items[1].PriceAlterations)
		var evt struct {
			Items []struct {
				ItemPrice []map[string]any `json:"itemPrice"`
			} `json:"items"`
		}
		require.NoError(t, json.Unmarshal(published[0].Payload, &evt))
		assert.Equal(t, []any{
			map[string]any{"name": "VIP", "priceType": "recurring", "price": map[string]any{"dutyFreeAmount": map[string]any{"unit": "EUR", "value": -4.0}}},
			map[string]any{"name": "Summer", "priceType": "recurring", "price": map[string]any{"dutyFreeAmount": map[string]any{"unit": "EUR", "value": -1.01}}},
		}, evt.Items[0].ItemPrice[0]["priceAlteration"], "the published cart carries the alterations on the recurring entry")
		assert.NotContains(t, evt.Items[1].ItemPrice[0], "priceAlteration", "no discount, no key")

		// The campaign ended: the next answer has no discount, so the item loses its alterations.
		cmd.Items[0].Discounts = nil
		require.NoError(t, uc.UpdatePrice(ctx, cmd))
		assert.Empty(t, cart.Items[0].PriceAlterations)
	})

	t.Run("a repriced cart that loses its fee has no oneTime left", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewUpdatePriceUseCase(mockRepo)
		cmd := ports.UpdateCartPriceCommand{
			CartID: "cart-1", ForVersion: 2, Total: 48, Net: 40, Tax: 8, TaxRate: 0.2, Currency: "EUR",
			Items: []ports.ItemPriceDTO{{ItemID: "item-1", UnitAmount: 40, Currency: "EUR"}},
		}
		cart := &domain.Cart{
			ID: "cart-1", Version: 2,
			OneTimeAmount: 217.8, OneTimeNetAmount: 198, OneTimeTaxAmount: 19.8, OneTimeTaxRate: 0.1,
			Items: []domain.CartItem{{ID: "item-1", OneTimeUnitAmount: 99, OneTimeTaxRate: 0.1, OneTimeNetAmount: 198, OneTimeTaxAmount: 19.8}},
		}
		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)
		var published []domain.OutboxEvent
		mockRepo.On("Save", ctx, cart, mock.AnythingOfType("[]domain.OutboxEvent")).
			Run(func(a mock.Arguments) { published = a.Get(2).([]domain.OutboxEvent) }).Return(nil)

		require.NoError(t, uc.UpdatePrice(ctx, cmd))

		assert.Zero(t, cart.OneTimeAmount)
		assert.Zero(t, cart.OneTimeNetAmount)
		assert.Zero(t, cart.OneTimeTaxAmount)
		assert.Zero(t, cart.OneTimeTaxRate)
		assert.Zero(t, cart.Items[0].OneTimeUnitAmount)
		assert.Zero(t, cart.Items[0].OneTimeNetAmount)
		var evt map[string]any
		require.NoError(t, json.Unmarshal(published[0].Payload, &evt))
		assert.Len(t, evt["cartTotalPrice"], 1, "only the recurring entry")
	})

	// Pricing without a taxRate leaves the rate unknown (nil), never 0: the published recurring
	// itemPrice entry then omits taxRate, while a real 0% rate is kept and emitted.
	t.Run("an unknown item rate stays unknown and a real 0 is kept, in the published itemPrice", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewUpdatePriceUseCase(mockRepo)
		cmd := ports.UpdateCartPriceCommand{
			CartID: "cart-1", ForVersion: 2, Total: 48, Net: 40, Tax: 8, TaxRate: 0.2, Currency: "EUR",
			Items: []ports.ItemPriceDTO{
				{ItemID: "item-1", UnitAmount: 40, Currency: "EUR"},
				{ItemID: "item-2", UnitAmount: 5, Currency: "EUR", TaxRate: fp(0)},
			},
		}
		cart := &domain.Cart{ID: "cart-1", Version: 2, Items: []domain.CartItem{
			{ID: "item-1", TaxRate: fp(0.24)}, {ID: "item-2"},
		}}
		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)
		var published []domain.OutboxEvent
		mockRepo.On("Save", ctx, cart, mock.AnythingOfType("[]domain.OutboxEvent")).
			Run(func(a mock.Arguments) { published = a.Get(2).([]domain.OutboxEvent) }).Return(nil)

		require.NoError(t, uc.UpdatePrice(ctx, cmd))

		assert.Nil(t, cart.Items[0].TaxRate, "no rate from Pricing: unknown, the old rate is not kept")
		require.NotNil(t, cart.Items[1].TaxRate)
		assert.Equal(t, 0.0, *cart.Items[1].TaxRate)
		var evt struct {
			Items []struct {
				ItemPrice []map[string]any `json:"itemPrice"`
			} `json:"items"`
		}
		require.NoError(t, json.Unmarshal(published[0].Payload, &evt))
		assert.NotContains(t, evt.Items[0].ItemPrice[0], "taxRate")
		assert.Contains(t, evt.Items[1].ItemPrice[0], "taxRate")
		assert.Equal(t, 0.0, evt.Items[1].ItemPrice[0]["taxRate"])
	})

	t.Run("a stale update leaves the stored fee alone", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewUpdatePriceUseCase(mockRepo)
		cart := &domain.Cart{ID: "cart-1", Version: 3, OneTimeAmount: 10}
		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)
		require.NoError(t, uc.UpdatePrice(ctx, ports.UpdateCartPriceCommand{CartID: "cart-1", ForVersion: 2}))
		assert.Equal(t, 10.0, cart.OneTimeAmount)
		mockRepo.AssertNotCalled(t, "Save")
	})

	t.Run("Should discard stale update", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewUpdatePriceUseCase(mockRepo)

		cmd := ports.UpdateCartPriceCommand{
			CartID:     "cart-1",
			ForVersion: 1,
		}

		cart := &domain.Cart{
			ID:      "cart-1",
			Version: 2, // Different version
		}

		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)

		err := uc.UpdatePrice(ctx, cmd)

		assert.NoError(t, err) // Should silently discard
		mockRepo.AssertExpectations(t)
	})

	t.Run("Should fail if cart not found", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewUpdatePriceUseCase(mockRepo)

		cmd := ports.UpdateCartPriceCommand{CartID: "cart-1"}

		mockRepo.On("Get", ctx, "cart-1").Return(nil, nil)

		err := uc.UpdatePrice(ctx, cmd)

		assert.ErrorIs(t, err, ports.ErrCartNotFound)
		assert.True(t, rabbitmq.IsPermanent(err), "a cart that does not exist never appears: dead-letter, do not retry")
		assert.Contains(t, err.Error(), "cart not found: cart-1")
	})

	t.Run("Should propagate repo get error", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewUpdatePriceUseCase(mockRepo)

		cmd := ports.UpdateCartPriceCommand{CartID: "cart-1"}

		mockRepo.On("Get", ctx, "cart-1").Return(nil, errors.New("db error"))

		err := uc.UpdatePrice(ctx, cmd)

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "db error")
	})

	t.Run("Should propagate repo save error", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewUpdatePriceUseCase(mockRepo)

		cmd := ports.UpdateCartPriceCommand{
			CartID:     "cart-1",
			ForVersion: 1,
		}

		cart := &domain.Cart{ID: "cart-1", Version: 1}

		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)
		mockRepo.On("Save", ctx, cart, mock.AnythingOfType("[]domain.OutboxEvent")).Return(errors.New("db error"))

		err := uc.UpdatePrice(ctx, cmd)

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to save price update")
	})
}

// Pricing computes the cart's one-time total and the items' fees from the same items, so a
// totalPrice.oneTime without any itemPrices[].oneTime (or the reverse) is a Pricing bug. The cart
// stores the answer as sent (rejecting would leave it in Pricing for good) and logs a warning.
func TestUpdatePriceUseCase_InconsistentOneTimePairIsLogged(t *testing.T) {
	ctx := context.Background()
	itemFee := &ports.OneTimeItemPrice{UnitAmount: 99, TaxRate: 0.1, NetAmount: 198, TaxAmount: 19.8}
	totalFee := &ports.OneTimeTotal{Total: 217.8, Net: 198, Tax: 19.8, TaxRate: 0.1}
	cases := map[string]struct {
		items   []ports.ItemPriceDTO
		total   *ports.OneTimeTotal
		warning bool
	}{
		"consistent fee":           {[]ports.ItemPriceDTO{{ItemID: "i1", OneTime: itemFee}}, totalFee, false},
		"no fee at all":            {[]ports.ItemPriceDTO{{ItemID: "i1"}}, nil, false},
		"total fee without items":  {[]ports.ItemPriceDTO{{ItemID: "i1"}}, totalFee, true},
		"item fee without a total": {[]ports.ItemPriceDTO{{ItemID: "i1", OneTime: itemFee}}, nil, true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(prev)

			mockRepo := new(MockCartRepository)
			cart := &domain.Cart{ID: "cart-1", Version: 1, Items: []domain.CartItem{{ID: "i1"}}}
			mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)
			mockRepo.On("Save", ctx, cart, mock.AnythingOfType("[]domain.OutboxEvent")).Return(nil)

			err := usecase.NewUpdatePriceUseCase(mockRepo).UpdatePrice(ctx,
				ports.UpdateCartPriceCommand{CartID: "cart-1", ForVersion: 1, Items: c.items, OneTime: c.total})

			require.NoError(t, err, "the answer is stored, not rejected")
			mockRepo.AssertCalled(t, "Save", ctx, cart, mock.AnythingOfType("[]domain.OutboxEvent"))
			if c.warning {
				assert.Contains(t, logs.String(), "level=WARN")
				assert.Contains(t, logs.String(), "inconsistent one-time fee")
			} else {
				assert.NotContains(t, logs.String(), "inconsistent one-time fee")
			}
		})
	}
}
