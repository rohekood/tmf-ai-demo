package usecase_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/usecase"
)

const (
	usageOffering = "11111111-1111-4111-8111-111111111111"
	usageCustomer = "22222222-2222-4222-8222-222222222222"
)

func usageQuery() domain.UsageQuery {
	return domain.UsageQuery{CustomerID: usageCustomer, OfferingID: usageOffering, UsageType: "data", Quantity: 1500, Date: at}
}

func usageRepo() *fakeRepo {
	repo := newFakeRepo()
	repo.usage = map[string][]domain.UsagePrice{usageOffering: {{UsageType: "data", UnitAmount: "0.000500", Currency: "EUR", TaxCategory: "reduced"}}}
	repo.tiers[usageCustomer] = "VIP"
	return repo
}

func TestSyncCatalog_StoresAndRemovesTheUsagePrices(t *testing.T) {
	repo := newFakeRepo()
	uc := usecase.NewSyncCatalogUseCase(repo, usecase.NewRepriceUseCase(repo, domain.FlatTax(0)))
	prices := []domain.UsagePrice{{UsageType: "data"}}
	require.NoError(t, uc.SyncUsagePrices(context.Background(), "o1", prices, at))
	assert.Equal(t, prices, repo.usage["o1"])
	assert.Equal(t, at, repo.usageAt)
	require.NoError(t, uc.RemoveUsagePrices(context.Background(), "o1", at))
	assert.Equal(t, "o1", repo.usageRemoved)

	repo.failures["UpsertUsagePrices"] = errors.New("db down")
	repo.failures["RemoveUsagePrices"] = errors.New("db down")
	assert.Error(t, uc.SyncUsagePrices(context.Background(), "o1", prices, at))
	assert.Error(t, uc.RemoveUsagePrices(context.Background(), "o1", at))
}

func TestQuoteUsage_PricesTheWholeQuantityWithTheTierAndCampaigns(t *testing.T) {
	repo := usageRepo()
	repo.campaigns["c1"] = domain.Campaign{ID: "c1", Name: "Promo", Percent: 10, ValidFrom: at.Add(-time.Hour), ValidTo: at.Add(time.Hour)}
	uc := usecase.NewUsagePriceUseCase(repo, domain.TaxTable{Default: 0.24, Rates: map[string]float64{"reduced": 0.10}})

	q, err := uc.QuoteUsage(context.Background(), usageQuery())

	require.NoError(t, err)
	// 0.0005 x 1500 = 0.75, less 20% (VIP) and 10% (campaign) = 0.525 -> 0.53; tax 10% = 0.053 -> 0.05.
	assert.Equal(t, domain.UsageQuote{Currency: "EUR", NetAmount: "0.53", TaxAmount: "0.05", TaxRate: "0.1"}, q)
}

func TestQuoteUsage_RegionRateFollowsTheCustomersCountry(t *testing.T) {
	uc := usecase.NewUsagePriceUseCase(usageRepoIn(""), domain.TaxTable{Default: 0.24, Rates: map[string]float64{"reduced": 0.10, "reduced@EE": 0.09}})
	q, err := uc.QuoteUsage(context.Background(), usageQuery())
	require.NoError(t, err)
	assert.Equal(t, "0.1", q.TaxRate)

	uc = usecase.NewUsagePriceUseCase(usageRepoIn("EE"), domain.TaxTable{Default: 0.24, Rates: map[string]float64{"reduced": 0.10, "reduced@EE": 0.09}})
	q, err = uc.QuoteUsage(context.Background(), usageQuery())
	require.NoError(t, err)
	assert.Equal(t, "0.09", q.TaxRate)
}

func usageRepoIn(country string) *fakeRepo {
	repo := usageRepo()
	repo.countries[usageCustomer] = country
	return repo
}

func TestQuoteUsage_Outcomes(t *testing.T) {
	uc := func(repo *fakeRepo) func(domain.UsageQuery) error {
		return func(q domain.UsageQuery) error {
			_, err := usecase.NewUsagePriceUseCase(repo, domain.FlatTax(0.24)).QuoteUsage(context.Background(), q)
			return err
		}
	}
	bad := usageQuery()
	bad.Quantity = 0
	assert.ErrorIs(t, uc(usageRepo())(bad), domain.ErrInvalidUsageQuery)

	other := usageQuery()
	other.UsageType = "sms"
	assert.ErrorIs(t, uc(usageRepo())(other), domain.ErrNoUsagePrice)

	noCustomer := usageRepo()
	delete(noCustomer.tiers, usageCustomer)
	assert.ErrorIs(t, uc(noCustomer)(usageQuery()), domain.ErrCustomerNotReplicated)

	noPriceAndNoCustomer := newFakeRepo()
	assert.ErrorIs(t, uc(noPriceAndNoCustomer)(usageQuery()), domain.ErrNoUsagePrice, "no price wins: it does not depend on the customer")

	for _, op := range []string{"GetUsagePrice", "GetCustomerTier", "GetCustomerCountry", "GetCampaigns"} {
		repo := usageRepo()
		repo.failures[op] = errors.New("db down")
		err := uc(repo)(usageQuery())
		require.Error(t, err, op)
		assert.NotErrorIs(t, err, domain.ErrNoUsagePrice, op)
		assert.NotErrorIs(t, err, domain.ErrCustomerNotReplicated, op)
	}
}
