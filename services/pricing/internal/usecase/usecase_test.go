package usecase_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/usecase"
)

// fakeRepo is an in-memory ports.Repository with switchable failures.
type fakeRepo struct {
	prices   map[string]domain.ListPrice
	tiers    map[string]string
	removed  map[string]time.Time
	events   []domain.OutboxEvent
	failures map[string]error
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{prices: map[string]domain.ListPrice{}, tiers: map[string]string{}, failures: map[string]error{}}
}

func (f *fakeRepo) UpsertPrice(_ context.Context, p domain.ListPrice) error {
	if err := f.failures["UpsertPrice"]; err != nil {
		return err
	}
	f.prices[p.OfferingID] = p
	return nil
}

func (f *fakeRepo) RemovePrice(_ context.Context, id string, at time.Time) error {
	if err := f.failures["RemovePrice"]; err != nil {
		return err
	}
	f.removed = map[string]time.Time{id: at}
	return nil
}

func (f *fakeRepo) GetPrices(_ context.Context, ids []string) (map[string]domain.ListPrice, error) {
	if err := f.failures["GetPrices"]; err != nil {
		return nil, err
	}
	out := map[string]domain.ListPrice{}
	for _, id := range ids {
		if p, ok := f.prices[id]; ok {
			out[id] = p
		}
	}
	return out, nil
}

func (f *fakeRepo) UpsertCustomerTier(_ context.Context, id, tier string, _ time.Time) error {
	if err := f.failures["UpsertCustomerTier"]; err != nil {
		return err
	}
	f.tiers[id] = tier
	return nil
}

func (f *fakeRepo) GetCustomerTier(_ context.Context, id string) (string, bool, error) {
	if err := f.failures["GetCustomerTier"]; err != nil {
		return "", false, err
	}
	tier, ok := f.tiers[id]
	return tier, ok, nil
}

func (f *fakeRepo) SaveEvents(_ context.Context, events []domain.OutboxEvent) error {
	if err := f.failures["SaveEvents"]; err != nil {
		return err
	}
	f.events = append(f.events, events...)
	return nil
}

var at = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func TestSyncCatalog_StoresThePrice(t *testing.T) {
	repo := newFakeRepo()
	require.NoError(t, usecase.NewSyncCatalogUseCase(repo).SyncOffering(context.Background(), "o1", 49.9, "EUR", at))
	assert.Equal(t, domain.ListPrice{OfferingID: "o1", Amount: 49.9, Currency: "EUR", UpdatedAt: at}, repo.prices["o1"])

	repo.failures["UpsertPrice"] = errors.New("db down")
	assert.Error(t, usecase.NewSyncCatalogUseCase(repo).SyncOffering(context.Background(), "o1", 1, "EUR", at))
}

func TestSyncCatalog_RemovesThePrice(t *testing.T) {
	repo := newFakeRepo()
	require.NoError(t, usecase.NewSyncCatalogUseCase(repo).RemoveOffering(context.Background(), "o1", at))
	assert.Equal(t, map[string]time.Time{"o1": at}, repo.removed)

	repo.failures["RemovePrice"] = errors.New("db down")
	assert.Error(t, usecase.NewSyncCatalogUseCase(repo).RemoveOffering(context.Background(), "o1", at))
}

func TestSyncCustomer_StoresTheTier(t *testing.T) {
	repo := newFakeRepo()
	require.NoError(t, usecase.NewSyncCustomerUseCase(repo).SyncCustomerTier(context.Background(), "u1", "VIP", at))
	assert.Equal(t, "VIP", repo.tiers["u1"])

	repo.failures["UpsertCustomerTier"] = errors.New("db down")
	assert.Error(t, usecase.NewSyncCustomerUseCase(repo).SyncCustomerTier(context.Background(), "u1", "VIP", at))
}

func session() domain.CartSession {
	return domain.CartSession{CartID: "c1", CustomerID: "u1", Version: 7,
		Items: []domain.CartItem{{ID: "i1", OfferingID: "o1", Quantity: 2}}}
}

func seeded() *fakeRepo {
	repo := newFakeRepo()
	repo.prices["o1"] = domain.ListPrice{OfferingID: "o1", Amount: 50, Currency: "EUR"}
	repo.tiers["u1"] = domain.TierVIP
	return repo
}

func TestPriceCart_AnswersForTheCartVersion(t *testing.T) {
	repo := seeded()
	require.NoError(t, usecase.NewPriceCartUseCase(repo, 0).PriceCart(context.Background(), session()))

	require.Len(t, repo.events, 1)
	evt := repo.events[0]
	assert.Equal(t, rabbitmq.CmdCartPriceUpdate, evt.Topic)
	assert.Equal(t, domain.OutboxStatusPending, evt.Status)
	assert.NotEmpty(t, evt.ID)
	assert.JSONEq(t, `{
		"cartId": "c1", "forVersion": 7,
		"itemPrices": [{"itemId": "i1", "unitPrice": 40, "currency": "EUR",
			"discounts": [{"name": "VIP tier discount", "amount": -10}]}],
		"totalPrice": {"amount": 80, "netAmount": 80, "taxAmount": 0, "taxRate": 0, "currency": "EUR"}
	}`, string(evt.Payload))
}

// The total the cart takes is the gross amount; the net, the tax and the rate ride along.
func TestPriceCart_AnswerCarriesTheTax(t *testing.T) {
	repo := seeded()
	require.NoError(t, usecase.NewPriceCartUseCase(repo, 0.2).PriceCart(context.Background(), session()))

	require.Len(t, repo.events, 1)
	assert.JSONEq(t, `{
		"cartId": "c1", "forVersion": 7,
		"itemPrices": [{"itemId": "i1", "unitPrice": 40, "currency": "EUR",
			"discounts": [{"name": "VIP tier discount", "amount": -10}]}],
		"totalPrice": {"amount": 96, "netAmount": 80, "taxAmount": 16, "taxRate": 0.2, "currency": "EUR"}
	}`, string(repo.events[0].Payload))
}

func TestPriceCart_OmitsDiscountsForStandard(t *testing.T) {
	repo := seeded()
	repo.tiers["u1"] = domain.TierStandard
	require.NoError(t, usecase.NewPriceCartUseCase(repo, 0).PriceCart(context.Background(), session()))

	var msg map[string]any
	require.NoError(t, json.Unmarshal(repo.events[0].Payload, &msg))
	item := msg["itemPrices"].([]any)[0].(map[string]any)
	assert.NotContains(t, item, "discounts")
	assert.InDelta(t, 50, item["unitPrice"], 1e-9)
}

func TestPriceCart_LeavesTheCartAloneWhenItCannotPriceIt(t *testing.T) {
	t.Run("no customer", func(t *testing.T) {
		repo := seeded()
		s := session()
		s.CustomerID = ""
		require.NoError(t, usecase.NewPriceCartUseCase(repo, 0).PriceCart(context.Background(), s))
		assert.Empty(t, repo.events)
	})
	t.Run("customer tier not replicated", func(t *testing.T) {
		repo := seeded()
		delete(repo.tiers, "u1")
		require.NoError(t, usecase.NewPriceCartUseCase(repo, 0).PriceCart(context.Background(), session()))
		assert.Empty(t, repo.events)
	})
	t.Run("offering price not replicated", func(t *testing.T) {
		repo := seeded()
		delete(repo.prices, "o1")
		require.NoError(t, usecase.NewPriceCartUseCase(repo, 0).PriceCart(context.Background(), session()))
		assert.Empty(t, repo.events)
	})
	t.Run("one of several offerings has no price", func(t *testing.T) {
		// All or nothing: the priced item must not be answered on its own.
		repo := seeded()
		s := session()
		s.Items = append(s.Items, domain.CartItem{ID: "i2", OfferingID: "o2", Quantity: 1})
		require.NoError(t, usecase.NewPriceCartUseCase(repo, 0).PriceCart(context.Background(), s))
		assert.Empty(t, repo.events)
	})
	t.Run("empty cart", func(t *testing.T) {
		repo := seeded()
		s := session()
		s.Items = nil
		require.NoError(t, usecase.NewPriceCartUseCase(repo, 0).PriceCart(context.Background(), s))
		assert.Empty(t, repo.events)
	})
	t.Run("mixed currencies", func(t *testing.T) {
		repo := seeded()
		repo.prices["o2"] = domain.ListPrice{OfferingID: "o2", Amount: 5, Currency: "USD"}
		s := session()
		s.Items = append(s.Items, domain.CartItem{ID: "i2", OfferingID: "o2", Quantity: 1})
		require.NoError(t, usecase.NewPriceCartUseCase(repo, 0).PriceCart(context.Background(), s))
		assert.Empty(t, repo.events)
	})
}

func TestPriceCart_RepositoryFailuresAreRetried(t *testing.T) {
	for _, op := range []string{"GetCustomerTier", "GetPrices", "SaveEvents"} {
		t.Run(op, func(t *testing.T) {
			repo := seeded()
			repo.failures[op] = errors.New("db down")
			err := usecase.NewPriceCartUseCase(repo, 0).PriceCart(context.Background(), session())
			require.Error(t, err)
			assert.False(t, rabbitmq.IsPermanent(err))
		})
	}
}
