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
	prices          map[string]domain.ListPrice
	tiers           map[string]string
	countries       map[string]string
	removed         map[string]time.Time
	events          []domain.OutboxEvent
	pending         map[string]domain.CartSession
	campaigns       map[string]domain.Campaign
	removedCampaign map[string]time.Time
	failures        map[string]error
	usage           map[string][]domain.UsagePrice
	usageAt         time.Time
	usageRemoved    string
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{prices: map[string]domain.ListPrice{}, tiers: map[string]string{}, countries: map[string]string{}, pending: map[string]domain.CartSession{}, campaigns: map[string]domain.Campaign{}, failures: map[string]error{}}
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

func (f *fakeRepo) UpsertUsagePrices(_ context.Context, id string, prices []domain.UsagePrice, at time.Time) error {
	if err := f.failures["UpsertUsagePrices"]; err != nil {
		return err
	}
	if f.usage == nil {
		f.usage = map[string][]domain.UsagePrice{}
	}
	f.usage[id], f.usageAt = prices, at
	return nil
}

func (f *fakeRepo) RemoveUsagePrices(_ context.Context, id string, at time.Time) error {
	if err := f.failures["RemoveUsagePrices"]; err != nil {
		return err
	}
	f.usageRemoved, f.usageAt = id, at
	return nil
}

func (f *fakeRepo) GetUsagePrice(_ context.Context, id, usageType string) (domain.UsagePrice, bool, error) {
	if err := f.failures["GetUsagePrice"]; err != nil {
		return domain.UsagePrice{}, false, err
	}
	for _, p := range f.usage[id] {
		if p.UsageType == usageType {
			return p, true, nil
		}
	}
	return domain.UsagePrice{}, false, nil
}

func (f *fakeRepo) UpsertCustomerTier(_ context.Context, id, tier, country string, _ time.Time) error {
	if err := f.failures["UpsertCustomerTier"]; err != nil {
		return err
	}
	f.tiers[id] = tier
	f.countries[id] = country
	return nil
}

func (f *fakeRepo) GetCustomerCountry(_ context.Context, id string) (string, error) {
	if err := f.failures["GetCustomerCountry"]; err != nil {
		return "", err
	}
	return f.countries[id], nil
}

func (f *fakeRepo) GetCustomerTier(_ context.Context, id string) (string, bool, error) {
	if err := f.failures["GetCustomerTier"]; err != nil {
		return "", false, err
	}
	tier, ok := f.tiers[id]
	return tier, ok, nil
}

func (f *fakeRepo) UpsertCampaign(_ context.Context, c domain.Campaign) error {
	if err := f.failures["UpsertCampaign"]; err != nil {
		return err
	}
	f.campaigns[c.ID] = c
	return nil
}

func (f *fakeRepo) RemoveCampaign(_ context.Context, id string, at time.Time) error {
	if err := f.failures["RemoveCampaign"]; err != nil {
		return err
	}
	f.removedCampaign = map[string]time.Time{id: at}
	return nil
}

func (f *fakeRepo) GetCampaigns(context.Context) ([]domain.Campaign, error) {
	if err := f.failures["GetCampaigns"]; err != nil {
		return nil, err
	}
	var out []domain.Campaign
	for _, c := range f.campaigns {
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeRepo) SavePendingCart(_ context.Context, c domain.CartSession) error {
	if err := f.failures["SavePendingCart"]; err != nil {
		return err
	}
	f.pending[c.CartID] = c
	return nil
}

func (f *fakeRepo) DeletePendingCart(_ context.Context, id string, version int) error {
	if err := f.failures["DeletePendingCart"]; err != nil {
		return err
	}
	if c, ok := f.pending[id]; ok && c.Version <= version {
		delete(f.pending, id)
	}
	return nil
}

func (f *fakeRepo) PrunePendingCarts(context.Context, time.Time) (int64, error) { return 0, nil }

func (f *fakeRepo) PendingCartsOfCustomer(_ context.Context, customerID string) ([]domain.CartSession, error) {
	if err := f.failures["PendingCartsOfCustomer"]; err != nil {
		return nil, err
	}
	var out []domain.CartSession
	for _, c := range f.pending {
		if c.CustomerID == customerID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeRepo) PendingCartsWithOfferings(_ context.Context, ids []string) ([]domain.CartSession, error) {
	if err := f.failures["PendingCartsWithOfferings"]; err != nil {
		return nil, err
	}
	var out []domain.CartSession
	for _, c := range f.pending {
		for _, it := range c.Items {
			for _, id := range ids {
				if it.OfferingID == id {
					out = append(out, c)
				}
			}
		}
	}
	return out, nil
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
	require.NoError(t, usecase.NewSyncCatalogUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).SyncOffering(context.Background(), domain.ListPrice{OfferingID: "o1", Amount: 49.9, Currency: "EUR", TaxCategory: "", UpdatedAt: at}))
	assert.Equal(t, domain.ListPrice{OfferingID: "o1", Amount: 49.9, Currency: "EUR", UpdatedAt: at}, repo.prices["o1"])

	repo.failures["UpsertPrice"] = errors.New("db down")
	assert.Error(t, usecase.NewSyncCatalogUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).SyncOffering(context.Background(), domain.ListPrice{OfferingID: "o1", Amount: 1, Currency: "EUR", TaxCategory: "", UpdatedAt: at}))
}

func TestSyncCatalog_RemovesThePrice(t *testing.T) {
	repo := newFakeRepo()
	require.NoError(t, usecase.NewSyncCatalogUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).RemoveOffering(context.Background(), "o1", at))
	assert.Equal(t, map[string]time.Time{"o1": at}, repo.removed)

	repo.failures["RemovePrice"] = errors.New("db down")
	assert.Error(t, usecase.NewSyncCatalogUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).RemoveOffering(context.Background(), "o1", at))
}

func TestSyncCustomer_StoresTheTier(t *testing.T) {
	repo := newFakeRepo()
	require.NoError(t, usecase.NewSyncCustomerUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).SyncCustomerTier(context.Background(), "u1", "VIP", "", at))
	assert.Equal(t, "VIP", repo.tiers["u1"])

	repo.failures["UpsertCustomerTier"] = errors.New("db down")
	assert.Error(t, usecase.NewSyncCustomerUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).SyncCustomerTier(context.Background(), "u1", "VIP", "", at))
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
	require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(context.Background(), session()))

	require.Len(t, repo.events, 1)
	evt := repo.events[0]
	assert.Equal(t, rabbitmq.CmdCartPriceUpdate, evt.Topic)
	assert.Equal(t, domain.OutboxStatusPending, evt.Status)
	assert.NotEmpty(t, evt.ID)
	assert.JSONEq(t, `{
		"cartId": "c1", "forVersion": 7,
		"itemPrices": [{"itemId": "i1", "unitPrice": 40, "currency": "EUR", "taxRate": 0,
			"discounts": [{"name": "VIP tier discount", "amount": -10}]}],
		"totalPrice": {"amount": 80, "netAmount": 80, "taxAmount": 0, "taxRate": 0, "currency": "EUR"}
	}`, string(evt.Payload))
}

// The total the cart takes is the gross amount; the net, the tax and the rate ride along.
func TestPriceCart_AnswerCarriesTheTax(t *testing.T) {
	repo := seeded()
	require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0.2)).PriceCart(context.Background(), session()))

	require.Len(t, repo.events, 1)
	assert.JSONEq(t, `{
		"cartId": "c1", "forVersion": 7,
		"itemPrices": [{"itemId": "i1", "unitPrice": 40, "currency": "EUR", "taxRate": 0.2,
			"discounts": [{"name": "VIP tier discount", "amount": -10}]}],
		"totalPrice": {"amount": 96, "netAmount": 80, "taxAmount": 16, "taxRate": 0.2, "currency": "EUR"}
	}`, string(repo.events[0].Payload))
}

// An offering with a reduced-rate tax category and a standard one in one cart: each item
// carries its own rate, the total rate is the effective one.
func TestPriceCart_MixedRatesAnswerPerItemRates(t *testing.T) {
	repo := seeded()
	repo.tiers["u1"] = domain.TierStandard
	repo.prices["o2"] = domain.ListPrice{OfferingID: "o2", Amount: 20, Currency: "EUR", TaxCategory: "reduced"}
	tax := domain.TaxTable{Default: 0.24, Rates: map[string]float64{"reduced": 0.10}}
	s := session()
	s.Items = append(s.Items, domain.CartItem{ID: "i2", OfferingID: "o2", Quantity: 1})
	require.NoError(t, usecase.NewPriceCartUseCase(repo, tax).PriceCart(context.Background(), s))

	require.Len(t, repo.events, 1)
	assert.JSONEq(t, `{
		"cartId": "c1", "forVersion": 7,
		"itemPrices": [
			{"itemId": "i1", "unitPrice": 50, "currency": "EUR", "taxRate": 0.24},
			{"itemId": "i2", "unitPrice": 20, "currency": "EUR", "taxRate": 0.1}],
		"totalPrice": {"amount": 146, "netAmount": 120, "taxAmount": 26, "taxRate": 0.2167, "currency": "EUR"}
	}`, string(repo.events[0].Payload))
}

// An install fee is answered as its own oneTime price on the item and in the total, next to the
// recurring price; the recurring amounts (the ones the cart takes today) do not include it, and
// the tier discount does not touch it.
func TestPriceCart_AnswersTheOneTimeFeeAsASeparatePrice(t *testing.T) {
	repo := seeded()
	repo.prices["o1"] = domain.ListPrice{OfferingID: "o1", Amount: 50, Currency: "EUR",
		OneTime: &domain.OneTimeFee{Amount: 99, Currency: "EUR", TaxCategory: "reduced"}}
	tax := domain.TaxTable{Default: 0.24, Rates: map[string]float64{"reduced": 0.10}}
	require.NoError(t, usecase.NewPriceCartUseCase(repo, tax).PriceCart(context.Background(), session()))

	require.Len(t, repo.events, 1)
	assert.JSONEq(t, `{
		"cartId": "c1", "forVersion": 7,
		"itemPrices": [{"itemId": "i1", "unitPrice": 40, "currency": "EUR", "taxRate": 0.24,
			"discounts": [{"name": "VIP tier discount", "amount": -10}],
			"oneTime": {"priceType": "oneTime", "unitPrice": 99, "currency": "EUR", "taxRate": 0.1, "netAmount": 198, "taxAmount": 19.8}}],
		"totalPrice": {"amount": 99.2, "netAmount": 80, "taxAmount": 19.2, "taxRate": 0.24, "currency": "EUR",
			"oneTime": {"priceType": "oneTime", "amount": 217.8, "netAmount": 198, "taxAmount": 19.8, "taxRate": 0.1, "currency": "EUR"}}
	}`, string(repo.events[0].Payload))
}

// The customer's country is the tax region: a "category@REGION" rate applies only to customers of
// that country; every other customer (and one without a country) is taxed at the category's rate.
func TestPriceCart_RegionRateFollowsTheCustomersCountry(t *testing.T) {
	tax := domain.TaxTable{Default: 0.24, Rates: map[string]float64{"reduced": 0.10, "reduced@EE": 0.09}}
	for country, want := range map[string]string{"EE": `"taxRate":0.09}],"totalPrice"`, "ee": `"taxRate":0.09}],"totalPrice"`, "LV": `"taxRate":0.1}],"totalPrice"`, "": `"taxRate":0.1}],"totalPrice"`} {
		repo := seeded()
		repo.tiers["u1"] = domain.TierStandard
		repo.countries["u1"] = country
		repo.prices["o1"] = domain.ListPrice{OfferingID: "o1", Amount: 50, Currency: "EUR", TaxCategory: "reduced"}
		require.NoError(t, usecase.NewPriceCartUseCase(repo, tax).PriceCart(context.Background(), session()))
		require.Len(t, repo.events, 1)
		assert.Contains(t, string(repo.events[0].Payload), want, "country %q", country)
	}
}

func TestPriceCart_CountryLookupFailureIsReturned(t *testing.T) {
	repo := seeded()
	repo.tiers["u1"] = domain.TierStandard
	repo.failures["GetCustomerCountry"] = errors.New("db down")
	assert.Error(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(context.Background(), session()))
	assert.Empty(t, repo.events)
}

func TestSyncCustomer_ReplicatesTheCountry(t *testing.T) {
	repo := newFakeRepo()
	require.NoError(t, usecase.NewSyncCustomerUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).SyncCustomerTier(context.Background(), "u1", "VIP", "EE", time.Now()))
	assert.Equal(t, "EE", repo.countries["u1"])
}

func TestSyncOffering_ReplicatesTheTaxCategory(t *testing.T) {
	repo := newFakeRepo()
	at := time.Now()
	require.NoError(t, usecase.NewSyncCatalogUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).SyncOffering(context.Background(), domain.ListPrice{OfferingID: "o1", Amount: 10, Currency: "EUR", TaxCategory: "reduced", UpdatedAt: at}))
	assert.Equal(t, "reduced", repo.prices["o1"].TaxCategory)
}

func TestPriceCart_OmitsDiscountsForStandard(t *testing.T) {
	repo := seeded()
	repo.tiers["u1"] = domain.TierStandard
	require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(context.Background(), session()))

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
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(context.Background(), s))
		assert.Empty(t, repo.events)
	})
	t.Run("customer tier not replicated", func(t *testing.T) {
		repo := seeded()
		delete(repo.tiers, "u1")
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(context.Background(), session()))
		assert.Empty(t, repo.events)
	})
	t.Run("offering price not replicated", func(t *testing.T) {
		repo := seeded()
		delete(repo.prices, "o1")
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(context.Background(), session()))
		assert.Empty(t, repo.events)
	})
	t.Run("one of several offerings has no price", func(t *testing.T) {
		// All or nothing: the priced item must not be answered on its own.
		repo := seeded()
		s := session()
		s.Items = append(s.Items, domain.CartItem{ID: "i2", OfferingID: "o2", Quantity: 1})
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(context.Background(), s))
		assert.Empty(t, repo.events)
	})
	t.Run("empty cart", func(t *testing.T) {
		repo := seeded()
		s := session()
		s.Items = nil
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(context.Background(), s))
		assert.Empty(t, repo.events)
	})
	t.Run("mixed currencies", func(t *testing.T) {
		repo := seeded()
		repo.prices["o2"] = domain.ListPrice{OfferingID: "o2", Amount: 5, Currency: "USD"}
		s := session()
		s.Items = append(s.Items, domain.CartItem{ID: "i2", OfferingID: "o2", Quantity: 1})
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(context.Background(), s))
		assert.Empty(t, repo.events)
	})
}

func TestPriceCart_RepositoryFailuresAreRetried(t *testing.T) {
	for _, op := range []string{"GetCustomerTier", "GetPrices", "GetCampaigns", "SaveEvents", "DeletePendingCart"} {
		t.Run(op, func(t *testing.T) {
			repo := seeded()
			repo.failures[op] = errors.New("db down")
			err := usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(context.Background(), session())
			require.Error(t, err)
			assert.False(t, rabbitmq.IsPermanent(err))
		})
	}
}

// A cart that waits for a replica row is remembered and priced when the row arrives.
func TestPriceCart_PendingCartIsPricedWhenTheMissingRowArrives(t *testing.T) {
	ctx := context.Background()
	t.Run("customer tier", func(t *testing.T) {
		repo := seeded()
		delete(repo.tiers, "u1")
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(ctx, session()))
		require.Empty(t, repo.events)
		require.Contains(t, repo.pending, "c1")

		require.NoError(t, usecase.NewSyncCustomerUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).SyncCustomerTier(ctx, "u1", "VIP", "", at))
		require.Len(t, repo.events, 1)
		assert.Contains(t, string(repo.events[0].Payload), `"forVersion":7`)
		assert.Empty(t, repo.pending, "a priced cart is no longer pending")
	})
	t.Run("offering price", func(t *testing.T) {
		repo := seeded()
		delete(repo.prices, "o1")
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(ctx, session()))
		require.Contains(t, repo.pending, "c1")

		require.NoError(t, usecase.NewSyncCatalogUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).SyncOffering(ctx, domain.ListPrice{OfferingID: "o1", Amount: 50, Currency: "EUR", TaxCategory: "", UpdatedAt: at}))
		require.Len(t, repo.events, 1)
		assert.Empty(t, repo.pending)
	})
	t.Run("a cart still missing another row stays pending", func(t *testing.T) {
		repo := seeded()
		s := session()
		s.Items = append(s.Items, domain.CartItem{ID: "i2", OfferingID: "o2", Quantity: 1})
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(ctx, s))

		require.NoError(t, usecase.NewSyncCatalogUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).SyncOffering(ctx, domain.ListPrice{OfferingID: "o1", Amount: 50, Currency: "EUR", TaxCategory: "", UpdatedAt: at}))
		assert.Empty(t, repo.events)
		assert.Contains(t, repo.pending, "c1")
	})
	t.Run("mixed currencies are remembered, nothing to price and no customer are not", func(t *testing.T) {
		repo := seeded()
		repo.prices["o2"] = domain.ListPrice{OfferingID: "o2", Amount: 5, Currency: "USD"}
		s := session()
		s.Items = append(s.Items, domain.CartItem{ID: "i2", OfferingID: "o2", Quantity: 1})
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(ctx, s))
		assert.Contains(t, repo.pending, "c1")

		repo = seeded()
		empty := session()
		empty.Items = nil
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(ctx, empty))
		noCustomer := session()
		noCustomer.CustomerID = ""
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(ctx, noCustomer))
		assert.Empty(t, repo.pending)
	})
	t.Run("a newer pending version is kept when an older one is priced", func(t *testing.T) {
		repo := seeded()
		repo.pending["c1"] = domain.CartSession{CartID: "c1", CustomerID: "u1", Version: 9}
		require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(ctx, session()))
		assert.Contains(t, repo.pending, "c1")
	})
}

func TestReprice_FailuresAreRetried(t *testing.T) {
	ctx := context.Background()
	for _, op := range []string{"PendingCartsOfCustomer", "GetCustomerTier"} {
		t.Run("customer "+op, func(t *testing.T) {
			repo := seeded()
			repo.pending["c1"] = session()
			repo.failures[op] = errors.New("db down")
			assert.Error(t, usecase.NewRepriceUseCase(repo, domain.FlatTax(0)).RepriceCustomer(ctx, "u1"))
		})
	}
	t.Run("offerings", func(t *testing.T) {
		repo := seeded()
		repo.failures["PendingCartsWithOfferings"] = errors.New("db down")
		assert.Error(t, usecase.NewRepriceUseCase(repo, domain.FlatTax(0)).RepriceOfferings(ctx, []string{"o1"}))
	})
	t.Run("saving the pending cart", func(t *testing.T) {
		repo := newFakeRepo()
		repo.failures["SavePendingCart"] = errors.New("db down")
		assert.Error(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(ctx, session()))
	})
	t.Run("the replica write succeeded but repricing fails", func(t *testing.T) {
		repo := seeded()
		repo.failures["PendingCartsOfCustomer"] = errors.New("db down")
		assert.Error(t, usecase.NewSyncCustomerUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).SyncCustomerTier(ctx, "u1", "VIP", "", at))
		repo.failures["PendingCartsWithOfferings"] = errors.New("db down")
		assert.Error(t, usecase.NewSyncCatalogUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0))).SyncOffering(ctx, domain.ListPrice{OfferingID: "o1", Amount: 1, Currency: "EUR", TaxCategory: "", UpdatedAt: at}))
	})
}

func TestSyncCampaign_StoresAndRemoves(t *testing.T) {
	repo := newFakeRepo()
	uc := usecase.NewSyncCampaignUseCase(repo)
	c := domain.Campaign{ID: "k1", Name: "Sale", Percent: 10, UpdatedAt: at}
	require.NoError(t, uc.SyncCampaign(context.Background(), c))
	assert.Equal(t, c, repo.campaigns["k1"])
	require.NoError(t, uc.RemoveCampaign(context.Background(), "k1", at))
	assert.Equal(t, map[string]time.Time{"k1": at}, repo.removedCampaign)

	repo.failures["UpsertCampaign"] = errors.New("db down")
	assert.Error(t, uc.SyncCampaign(context.Background(), c))
	repo.failures["RemoveCampaign"] = errors.New("db down")
	assert.Error(t, uc.RemoveCampaign(context.Background(), "k1", at))
}

func TestPriceCart_AppliesTheActiveCampaigns(t *testing.T) {
	repo := seeded()
	repo.tiers["u1"] = domain.TierStandard
	repo.campaigns["k1"] = domain.Campaign{ID: "k1", Name: "Winter sale", Percent: 10, OfferingIDs: []string{"o1"}}
	repo.campaigns["k2"] = domain.Campaign{ID: "k2", Name: "Autumn sale", Percent: 50, ValidTo: time.Now().Add(-time.Hour)}
	repo.campaigns["k3"] = domain.Campaign{ID: "k3", Name: "Other offering", Percent: 50, OfferingIDs: []string{"o9"}}
	require.NoError(t, usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)).PriceCart(context.Background(), session()))

	require.Len(t, repo.events, 1)
	assert.JSONEq(t, `{
		"cartId": "c1", "forVersion": 7,
		"itemPrices": [{"itemId": "i1", "unitPrice": 45, "currency": "EUR", "taxRate": 0,
			"discounts": [{"name": "Winter sale", "amount": -5}]}],
		"totalPrice": {"amount": 90, "netAmount": 90, "taxAmount": 0, "taxRate": 0, "currency": "EUR"}
	}`, string(repo.events[0].Payload))
}
