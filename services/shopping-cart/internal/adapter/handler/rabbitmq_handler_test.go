package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"tmf/pkg/contract"
	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/handler"
	"tmf/services/shopping-cart/internal/adapter/rpc"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// MockManageItemsUseCase mocks the ManageItemsUseCase
type MockManageItemsUseCase struct {
	mock.Mock
}

func (m *MockManageItemsUseCase) AddItem(ctx context.Context, cartID, customerID, offeringID, qualificationSessionID string, qty int) error {
	args := m.Called(ctx, cartID, customerID, offeringID, qualificationSessionID, qty)
	return args.Error(0)
}

func (m *MockManageItemsUseCase) RemoveItem(ctx context.Context, cartID, itemID string) error {
	args := m.Called(ctx, cartID, itemID)
	return args.Error(0)
}

// MockUpdatePriceUseCase mocks the UpdatePriceUseCase
type MockUpdatePriceUseCase struct {
	mock.Mock
}

func (m *MockUpdatePriceUseCase) UpdatePrice(ctx context.Context, cmd ports.UpdateCartPriceCommand) error {
	args := m.Called(ctx, cmd)
	return args.Error(0)
}

// MockSyncCatalogUseCase mocks the SyncCatalogUseCase
type MockSyncCatalogUseCase struct {
	mock.Mock
}

func (m *MockSyncCatalogUseCase) SyncOffering(ctx context.Context, offeringID string, price float64, currency string) error {
	args := m.Called(ctx, offeringID, price, currency)
	return args.Error(0)
}

// MockCartRepository mocks the CartRepository
type MockCartRepository struct {
	mock.Mock
}

func (m *MockCartRepository) Get(ctx context.Context, id string) (*domain.Cart, error) {
	args := m.Called(ctx, id)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*domain.Cart), args.Error(1)
}

func (m *MockCartRepository) Save(ctx context.Context, cart *domain.Cart, events []domain.OutboxEvent) error {
	args := m.Called(ctx, cart, events)
	return args.Error(0)
}

// WithCartLock is a passthrough: the tests assert the Get/Save calls, the lock is covered by
// the real-DB test in the repository package.
func (m *MockCartRepository) WithCartLock(ctx context.Context, cartID string, fn func(ctx context.Context) error) error {
	return fn(ctx)
}

func (m *MockCartRepository) GetPrice(ctx context.Context, offeringID string) (*domain.ProductPrice, error) {
	args := m.Called(ctx, offeringID)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*domain.ProductPrice), args.Error(1)
}

func (m *MockCartRepository) UpsertPrice(ctx context.Context, price *domain.ProductPrice) error {
	args := m.Called(ctx, price)
	return args.Error(0)
}

// MockPublisher mocks the Publisher
type MockPublisher struct {
	mock.Mock
}

func (m *MockPublisher) Publish(ctx context.Context, exchange, routingKey string, payload any) error {
	args := m.Called(ctx, exchange, routingKey, payload)
	return args.Error(0)
}

func (m *MockPublisher) PublishToQueue(ctx context.Context, queueName string, correlationID string, body any) error {
	args := m.Called(ctx, queueName, correlationID, body)
	return args.Error(0)
}

func (m *MockPublisher) DeclareTopicExchange(name string, durable, autoDelete, internal, noWait bool) error {
	args := m.Called(name, durable, autoDelete, internal, noWait)
	return args.Error(0)
}

func (m *MockPublisher) Close() error {
	args := m.Called()
	return args.Error(0)
}

func TestCartHandler_HandleAddItem(t *testing.T) {
	ctx := context.Background()

	t.Run("Should handle add item with qualification session", func(t *testing.T) {
		// Arrange
		mockManageUC := new(MockManageItemsUseCase)
		mockPriceUC := new(MockUpdatePriceUseCase)
		mockSyncUC := new(MockSyncCatalogUseCase)
		mockRepo := new(MockCartRepository)
		mockPub := new(MockPublisher)

		h := handler.NewCartHandler(mockManageUC, mockPriceUC, mockSyncUC, mockRepo, mockPub)

		payload := map[string]any{
			"cartId":                 "cart-123",
			"offeringId":             "offering-abc",
			"quantity":               2,
			"qualificationSessionId": "session-xyz",
		}
		payloadBytes, _ := json.Marshal(payload)

		mockManageUC.On("AddItem", ctx, "cart-123", "", "offering-abc", "session-xyz", 2).
			Return(nil)

		// Act
		err := h.HandleAddItem(ctx, payloadBytes)

		// Assert
		assert.NoError(t, err)
		mockManageUC.AssertExpectations(t)
	})

	t.Run("Should handle add item without qualification session", func(t *testing.T) {
		// Arrange
		mockManageUC := new(MockManageItemsUseCase)
		mockPriceUC := new(MockUpdatePriceUseCase)
		mockSyncUC := new(MockSyncCatalogUseCase)
		mockRepo := new(MockCartRepository)
		mockPub := new(MockPublisher)

		h := handler.NewCartHandler(mockManageUC, mockPriceUC, mockSyncUC, mockRepo, mockPub)

		payload := map[string]any{
			"cartId":     "cart-123",
			"offeringId": "offering-abc",
			"quantity":   1,
		}
		payloadBytes, _ := json.Marshal(payload)

		mockManageUC.On("AddItem", ctx, "cart-123", "", "offering-abc", "", 1).
			Return(nil)

		// Act
		err := h.HandleAddItem(ctx, payloadBytes)

		// Assert
		assert.NoError(t, err)
		mockManageUC.AssertExpectations(t)
	})

	t.Run("Should return the error when the qualification session is unavailable", func(t *testing.T) {
		mockManageUC := new(MockManageItemsUseCase)
		h := handler.NewCartHandler(mockManageUC, new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), new(MockCartRepository), new(MockPublisher))
		payloadBytes, _ := json.Marshal(map[string]any{
			"cartId": "cart-123", "offeringId": "offering-abc", "quantity": 1, "qualificationSessionId": "gone",
		})
		sessionErr := fmt.Errorf("failed to get qualification session: %w", rpc.ErrSessionUnavailable)
		mockManageUC.On("AddItem", ctx, "cart-123", "", "offering-abc", "gone", 1).Return(sessionErr)

		err := h.HandleAddItem(ctx, payloadBytes)

		assert.ErrorIs(t, err, rpc.ErrSessionUnavailable)
		mockManageUC.AssertExpectations(t)
	})

	t.Run("Should fail when payload is invalid JSON", func(t *testing.T) {
		// Arrange
		mockManageUC := new(MockManageItemsUseCase)
		mockPriceUC := new(MockUpdatePriceUseCase)
		mockSyncUC := new(MockSyncCatalogUseCase)
		mockRepo := new(MockCartRepository)
		mockPub := new(MockPublisher)

		h := handler.NewCartHandler(mockManageUC, mockPriceUC, mockSyncUC, mockRepo, mockPub)

		// Act
		err := h.HandleAddItem(ctx, []byte("invalid json"))

		// Assert
		assert.Error(t, err)
	})

	t.Run("Should propagate use case errors", func(t *testing.T) {
		// Arrange
		mockManageUC := new(MockManageItemsUseCase)
		mockPriceUC := new(MockUpdatePriceUseCase)
		mockSyncUC := new(MockSyncCatalogUseCase)
		mockRepo := new(MockCartRepository)
		mockPub := new(MockPublisher)

		h := handler.NewCartHandler(mockManageUC, mockPriceUC, mockSyncUC, mockRepo, mockPub)

		payload := map[string]any{
			"cartId":                 "cart-123",
			"offeringId":             "offering-abc",
			"quantity":               1,
			"qualificationSessionId": "session-expired",
		}
		payloadBytes, _ := json.Marshal(payload)

		mockManageUC.On("AddItem", ctx, "cart-123", "", "offering-abc", "session-expired", 1).
			Return(errors.New("session has expired"))

		// Act
		err := h.HandleAddItem(ctx, payloadBytes)

		// Assert
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "expired")
		mockManageUC.AssertExpectations(t)
	})
}

func TestCartHandler_HandleUpdatePrice(t *testing.T) {
	ctx := context.Background()
	newHandler := func(priceUC *MockUpdatePriceUseCase) *handler.CartHandler {
		return handler.NewCartHandler(new(MockManageItemsUseCase), priceUC, new(MockSyncCatalogUseCase), new(MockCartRepository), new(MockPublisher))
	}

	t.Run("maps the Pricing service payload to the command, keeping the priced version", func(t *testing.T) {
		mockPriceUC := new(MockUpdatePriceUseCase)
		// unitPrice is the price after the discounts, which the command carries to become the item's
		// priceAlteration. The total is
		// the gross amount (net 76.25 + tax 9.25 = 85.5); netAmount, taxAmount and taxRate explain
		// it and the cart stores them beside it.
		payload := `{
			"cartId": "cart-1", "forVersion": 4,
			"itemPrices": [
				{"itemId": "item-1", "unitPrice": 40, "currency": "EUR", "taxRate": 0.24, "discounts": [{"name": "VIP tier discount", "amount": -10}, {"name": "Summer", "amount": -2.5}]},
				{"itemId": "item-2", "unitPrice": 5.5, "currency": "EUR"}],
			"totalPrice": {"amount": 85.5, "netAmount": 76.25, "taxAmount": 9.25, "taxRate": 0.1213, "currency": "EUR"}}`
		mockPriceUC.On("UpdatePrice", ctx, ports.UpdateCartPriceCommand{
			CartID:     "cart-1",
			ForVersion: 4,
			Items: []ports.ItemPriceDTO{
				{ItemID: "item-1", UnitAmount: 40, Currency: "EUR", TaxRate: fp(0.24),
					Discounts: []ports.DiscountDTO{{Name: "VIP tier discount", Amount: -10}, {Name: "Summer", Amount: -2.5}}},
				{ItemID: "item-2", UnitAmount: 5.5, Currency: "EUR"},
			},
			Total:    85.5,
			Net:      76.25,
			Tax:      9.25,
			TaxRate:  0.1213,
			Currency: "EUR",
		}).Return(nil)

		require.NoError(t, newHandler(mockPriceUC).HandleUpdatePrice(ctx, []byte(payload)))
		mockPriceUC.AssertExpectations(t)
	})

	// Pricing adds a oneTime price to the item prices and to totalPrice (an install fee, gap-008
	// onetime fee pricing): the cart stores it next to the recurring amounts, which are taken
	// exactly as without a fee.
	t.Run("maps the oneTime price Pricing adds next to the recurring one", func(t *testing.T) {
		mockPriceUC := new(MockUpdatePriceUseCase)
		payload := `{
			"cartId": "cart-1", "forVersion": 4,
			"itemPrices": [
				{"itemId": "item-1", "unitPrice": 40, "currency": "EUR", "taxRate": 0.24,
				 "oneTime": {"priceType": "oneTime", "unitPrice": 99, "currency": "EUR", "taxRate": 0.1, "netAmount": 198, "taxAmount": 19.8}},
				{"itemId": "item-2", "unitPrice": 5, "currency": "EUR", "taxRate": 0.24}],
			"totalPrice": {"amount": 99.2, "netAmount": 80, "taxAmount": 19.2, "taxRate": 0.24, "currency": "EUR",
				"oneTime": {"priceType": "oneTime", "amount": 217.8, "netAmount": 198, "taxAmount": 19.8, "taxRate": 0.1, "currency": "EUR"}}}`
		mockPriceUC.On("UpdatePrice", ctx, ports.UpdateCartPriceCommand{
			CartID: "cart-1", ForVersion: 4,
			Items: []ports.ItemPriceDTO{
				{ItemID: "item-1", UnitAmount: 40, Currency: "EUR", TaxRate: fp(0.24),
					OneTime: &ports.OneTimeItemPrice{UnitAmount: 99, TaxRate: 0.1, NetAmount: 198, TaxAmount: 19.8}},
				{ItemID: "item-2", UnitAmount: 5, Currency: "EUR", TaxRate: fp(0.24)},
			},
			Total: 99.2, Net: 80, Tax: 19.2, TaxRate: 0.24, Currency: "EUR",
			OneTime: &ports.OneTimeTotal{Total: 217.8, Net: 198, Tax: 19.8, TaxRate: 0.1},
		}).Return(nil)

		require.NoError(t, newHandler(mockPriceUC).HandleUpdatePrice(ctx, []byte(payload)))
		mockPriceUC.AssertExpectations(t)
	})

	t.Run("returns the use case error", func(t *testing.T) {
		mockPriceUC := new(MockUpdatePriceUseCase)
		mockPriceUC.On("UpdatePrice", ctx, mock.AnythingOfType("ports.UpdateCartPriceCommand")).Return(errors.New("db down"))

		err := newHandler(mockPriceUC).HandleUpdatePrice(ctx, []byte(`{"cartId": "cart-1"}`))

		require.Error(t, err)
		assert.False(t, rabbitmq.IsPermanent(err), "a database error is retried")
	})

	t.Run("dead-letters a payload that can never be processed", func(t *testing.T) {
		for name, payload := range map[string]string{"invalid JSON": "invalid", "no cartId": `{"forVersion": 1}`} {
			t.Run(name, func(t *testing.T) {
				mockPriceUC := new(MockUpdatePriceUseCase)
				err := newHandler(mockPriceUC).HandleUpdatePrice(ctx, []byte(payload))
				require.Error(t, err)
				assert.True(t, rabbitmq.IsPermanent(err))
				mockPriceUC.AssertNotCalled(t, "UpdatePrice")
			})
		}
	})
}

func TestCartHandler_HandleAddItem_Customer(t *testing.T) {
	ctx := context.Background()
	const customerID = "5f0b8e4a-0000-4000-8000-000000000001"

	t.Run("passes the customer to the use case so the cart records it", func(t *testing.T) {
		uc := new(MockManageItemsUseCase)
		uc.On("AddItem", ctx, "cart-1", customerID, "offering-1", "", 1).Return(nil)
		h := handler.NewCartHandler(uc, new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), new(MockCartRepository), new(MockPublisher))

		err := h.HandleAddItem(ctx, []byte(`{"cartId":"cart-1","customerId":"`+customerID+`","offeringId":"offering-1","quantity":1}`))

		require.NoError(t, err)
		uc.AssertExpectations(t)
	})

	t.Run("the add is logged by cart id only, never the customer id", func(t *testing.T) {
		var buf bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(old)
		uc := new(MockManageItemsUseCase)
		uc.On("AddItem", ctx, "cart-1", customerID, "offering-1", "", 1).Return(nil)
		h := handler.NewCartHandler(uc, new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), new(MockCartRepository), new(MockPublisher))

		require.NoError(t, h.HandleAddItem(ctx, []byte(`{"cartId":"cart-1","customerId":"`+customerID+`","offeringId":"offering-1","quantity":1}`)))

		assert.Contains(t, buf.String(), "Adding item to cart")
		assert.Contains(t, buf.String(), "cart-1")
		assert.NotContains(t, buf.String(), customerID)
	})

	t.Run("a customerId that is not a uuid is dead-lettered, nothing is added", func(t *testing.T) {
		uc := new(MockManageItemsUseCase)
		h := handler.NewCartHandler(uc, new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), new(MockCartRepository), new(MockPublisher))

		err := h.HandleAddItem(ctx, []byte(`{"cartId":"cart-1","customerId":"not-a-uuid","offeringId":"offering-1","quantity":1}`))

		require.Error(t, err)
		assert.True(t, rabbitmq.IsPermanent(err), "a value that can never be stored is not retried")
		uc.AssertNotCalled(t, "AddItem")
	})
}

// offeringFixture loads the catalog-published ProductOffering event shared with the
// catalog service's tests (testdata/contracts/catalog/offering.created.json).
func offeringFixture(t *testing.T) []byte {
	t.Helper()
	return contract.Fixture(t, "catalog/offering.created.json")
}

func TestCartHandler_HandleCatalogEvent(t *testing.T) {
	ctx := context.Background()
	newHandler := func() (*handler.CartHandler, *MockSyncCatalogUseCase) {
		syncUC := new(MockSyncCatalogUseCase)
		return handler.NewCartHandler(new(MockManageItemsUseCase), new(MockUpdatePriceUseCase), syncUC, new(MockCartRepository), new(MockPublisher)), syncUC
	}
	withPrices := func(prices string) []byte {
		return []byte(`{"productOffering":{"id":"o1","productOfferingPrice":` + prices + `}}`)
	}

	t.Run("catalog-published offering populates the price from the recurring price", func(t *testing.T) {
		h, syncUC := newHandler()
		syncUC.On("SyncOffering", ctx, "0b1c3a52-7e0f-4d6e-9a53-3f6f1c2d8e41", 49.9, "EUR").Return(nil)

		assert.NoError(t, h.HandleCatalogEvent(ctx, offeringFixture(t)))
		syncUC.AssertExpectations(t)
	})

	t.Run("a price field renamed by the producer is a contract break, dead-lettered not synced", func(t *testing.T) {
		// The drift CS-F4 let through: the catalog publishes another key than the cart reads.
		h, syncUC := newHandler()
		drifted := bytes.ReplaceAll(offeringFixture(t), []byte(`"productOfferingPrice"`), []byte(`"prices"`))

		err := h.HandleCatalogEvent(ctx, drifted)
		assert.True(t, rabbitmq.IsPermanent(err), "got %v", err)
		syncUC.AssertNotCalled(t, "SyncOffering")
	})

	t.Run("falls back to the one_time price and ignores usage prices", func(t *testing.T) {
		h, syncUC := newHandler()
		syncUC.On("SyncOffering", ctx, "o1", 5.0, "USD").Return(nil)

		err := h.HandleCatalogEvent(ctx, withPrices(`[{"priceType":"usage","price":{"unit":"EUR","value":1}},{"priceType":"one_time","price":{"unit":"USD","value":5}}]`))
		assert.NoError(t, err)
		syncUC.AssertExpectations(t)
	})

	t.Run("propagates a sync error as transient", func(t *testing.T) {
		h, syncUC := newHandler()
		syncUC.On("SyncOffering", ctx, "o1", 5.0, "USD").Return(errors.New("db down"))

		err := h.HandleCatalogEvent(ctx, withPrices(`[{"priceType":"recurring","price":{"unit":"USD","value":5}}]`))
		assert.EqualError(t, err, "db down")
		assert.False(t, rabbitmq.IsPermanent(err))
	})

	t.Run("database rejecting the offering id is permanent, other database errors transient", func(t *testing.T) {
		for state, permanent := range map[string]bool{"22P02": true, "40P01": false, "08006": false} {
			h, syncUC := newHandler()
			syncUC.On("SyncOffering", ctx, "o1", 5.0, "USD").Return(fmt.Errorf("upsert price: %w", sqlStateError(state)))

			err := h.HandleCatalogEvent(ctx, withPrices(`[{"priceType":"recurring","price":{"unit":"USD","value":5}}]`))
			assert.Error(t, err, state)
			assert.Equal(t, permanent, rabbitmq.IsPermanent(err), state)
		}
	})

	t.Run("permanent error when there is no usable price", func(t *testing.T) {
		for name, p := range map[string][]byte{
			"no prices":  []byte(`{"productOffering":{"id":"o1"}}`),
			"usage only": withPrices(`[{"priceType":"usage","price":{"unit":"EUR","value":1}}]`),
		} {
			h, syncUC := newHandler()
			err := h.HandleCatalogEvent(ctx, p)
			assert.Error(t, err, name)
			assert.True(t, rabbitmq.IsPermanent(err), name)
			syncUC.AssertNotCalled(t, "SyncOffering")
		}
	})

	t.Run("permanent error when productOffering or its id is missing", func(t *testing.T) {
		for _, p := range []string{`{"id":"o1","price":{"amount":1}}`, `{"productOffering":{"name":"x"}}`} {
			h, _ := newHandler()
			err := h.HandleCatalogEvent(ctx, []byte(p))
			assert.Error(t, err)
			assert.True(t, rabbitmq.IsPermanent(err))
		}
	})

	t.Run("delete events are ignored", func(t *testing.T) {
		h, syncUC := newHandler()
		dctx := context.WithValue(ctx, rabbitmq.ContextKeyRoutingKey, "evt.catalog.offering.deleted")

		assert.NoError(t, h.HandleCatalogEvent(dctx, []byte(`{"id":"o1"}`)))
		syncUC.AssertNotCalled(t, "SyncOffering")
	})

	t.Run("invalid JSON is an error", func(t *testing.T) {
		h, _ := newHandler()
		assert.Error(t, h.HandleCatalogEvent(ctx, []byte("invalid")))
	})
}

func TestCartHandler_HandleGetCart(t *testing.T) {
	ctx := context.Background()

	t.Run("Should get cart successfully", func(t *testing.T) {
		mockManageUC := new(MockManageItemsUseCase)
		mockPriceUC := new(MockUpdatePriceUseCase)
		mockSyncUC := new(MockSyncCatalogUseCase)
		mockRepo := new(MockCartRepository)
		mockPub := new(MockPublisher)

		h := handler.NewCartHandler(mockManageUC, mockPriceUC, mockSyncUC, mockRepo, mockPub)

		payload := map[string]any{
			"cartId": "cart-1",
		}
		payloadBytes, _ := json.Marshal(payload)

		expectedCart := &domain.Cart{ID: "cart-1"}
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyReplyTo, "reply-queue")
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr-1")
		mockRepo.On("Get", ctx, "cart-1").Return(expectedCart, nil)
		mockPub.On("PublishToQueue", ctx, "reply-queue", "corr-1", expectedCart).Return(nil)

		err := h.HandleGetCart(ctx, payloadBytes)

		assert.NoError(t, err)
		mockRepo.AssertExpectations(t)
		mockPub.AssertExpectations(t)
	})

	// TMF663 ShoppingCart.validFor is a description of the cart, not a visibility rule: a cart past its
	// validFor.endDateTime and still inside the abandoned-cart grace is served as stored, with its
	// validFor and status unchanged, and the consumer judges the expiry (ARCHITECTURE.md 4.3a).
	t.Run("Should serve a cart past its validity within the grace as stored", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		mockPub := new(MockPublisher)
		h := handler.NewCartHandler(new(MockManageItemsUseCase), new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), mockRepo, mockPub)
		expired := &domain.Cart{ID: "cart-1", Status: domain.CartStatusActive, ValidForEnd: time.Now().UTC().Add(-48 * time.Hour)}
		ctx := context.WithValue(ctx, rabbitmq.ContextKeyReplyTo, "reply-queue")
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr-1")
		mockRepo.On("Get", ctx, "cart-1").Return(expired, nil)
		var served *domain.Cart
		mockPub.On("PublishToQueue", ctx, "reply-queue", "corr-1", mock.Anything).
			Run(func(a mock.Arguments) { served = a.Get(3).(*domain.Cart) }).Return(nil)

		err := h.HandleGetCart(ctx, []byte(`{"cartId":"cart-1"}`))

		require.NoError(t, err)
		require.NotNil(t, served)
		assert.Equal(t, domain.CartStatusActive, served.Status, "the status is not rewritten to an expired one")
		assert.True(t, served.ValidForEnd.Before(time.Now()), "validFor.endDateTime is served as stored")
	})

	t.Run("Should fail on invalid JSON", func(t *testing.T) {
		mockManageUC := new(MockManageItemsUseCase)
		mockPriceUC := new(MockUpdatePriceUseCase)
		mockSyncUC := new(MockSyncCatalogUseCase)
		mockRepo := new(MockCartRepository)
		mockPub := new(MockPublisher)

		h := handler.NewCartHandler(mockManageUC, mockPriceUC, mockSyncUC, mockRepo, mockPub)

		err := h.HandleGetCart(ctx, []byte("invalid"))

		assert.Error(t, err)
	})

	t.Run("Should fail if cart not found", func(t *testing.T) {
		mockManageUC := new(MockManageItemsUseCase)
		mockPriceUC := new(MockUpdatePriceUseCase)
		mockSyncUC := new(MockSyncCatalogUseCase)
		mockRepo := new(MockCartRepository)
		mockPub := new(MockPublisher)

		h := handler.NewCartHandler(mockManageUC, mockPriceUC, mockSyncUC, mockRepo, mockPub)

		payload := map[string]any{
			"cartId": "cart-1",
		}
		payloadBytes, _ := json.Marshal(payload)

		mockRepo.On("Get", ctx, "cart-1").Return(nil, errors.New("not found"))

		err := h.HandleGetCart(ctx, payloadBytes)

		assert.Error(t, err)
	})
}

func TestCartHandler_HandleRemoveItem(t *testing.T) {
	ctx := context.Background()

	t.Run("Should remove item successfully", func(t *testing.T) {
		mockManageUC := new(MockManageItemsUseCase)
		mockPriceUC := new(MockUpdatePriceUseCase)
		mockSyncUC := new(MockSyncCatalogUseCase)
		mockRepo := new(MockCartRepository)
		mockPub := new(MockPublisher)

		h := handler.NewCartHandler(mockManageUC, mockPriceUC, mockSyncUC, mockRepo, mockPub)

		payload := map[string]any{
			"cartId": "cart-123",
			"itemId": "item-abc",
		}
		payloadBytes, _ := json.Marshal(payload)

		rctx := context.WithValue(ctx, rabbitmq.ContextKeyReplyTo, "reply-queue")
		rctx = context.WithValue(rctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr-1")
		mockManageUC.On("RemoveItem", rctx, "cart-123", "item-abc").Return(nil)
		mockPub.On("PublishToQueue", rctx, "reply-queue", "corr-1",
			map[string]string{"cartId": "cart-123", "itemId": "item-abc", "status": "removed"}).Return(nil)

		err := h.HandleRemoveItem(rctx, payloadBytes)

		assert.NoError(t, err)
		mockManageUC.AssertExpectations(t)
		mockPub.AssertExpectations(t)
	})

	t.Run("Should fail when payload is invalid JSON", func(t *testing.T) {
		mockManageUC := new(MockManageItemsUseCase)
		mockPriceUC := new(MockUpdatePriceUseCase)
		mockSyncUC := new(MockSyncCatalogUseCase)
		mockRepo := new(MockCartRepository)
		mockPub := new(MockPublisher)

		h := handler.NewCartHandler(mockManageUC, mockPriceUC, mockSyncUC, mockRepo, mockPub)

		err := h.HandleRemoveItem(ctx, []byte("invalid json"))

		assert.Error(t, err)
	})

	t.Run("Should propagate use case errors", func(t *testing.T) {
		mockManageUC := new(MockManageItemsUseCase)
		mockPriceUC := new(MockUpdatePriceUseCase)
		mockSyncUC := new(MockSyncCatalogUseCase)
		mockRepo := new(MockCartRepository)
		mockPub := new(MockPublisher)

		h := handler.NewCartHandler(mockManageUC, mockPriceUC, mockSyncUC, mockRepo, mockPub)

		payload := map[string]any{
			"cartId": "cart-123",
			"itemId": "item-not-found",
		}
		payloadBytes, _ := json.Marshal(payload)

		rctx := context.WithValue(ctx, rabbitmq.ContextKeyReplyTo, "reply-queue")
		mockManageUC.On("RemoveItem", rctx, "cart-123", "item-not-found").
			Return(errors.New("item item-not-found not found in cart cart-123"))

		err := h.HandleRemoveItem(rctx, payloadBytes)

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
		mockManageUC.AssertExpectations(t)
	})
}

type sqlStateError string

func (e sqlStateError) Error() string    { return "ERROR: " + string(e) }
func (e sqlStateError) SQLState() string { return string(e) }
