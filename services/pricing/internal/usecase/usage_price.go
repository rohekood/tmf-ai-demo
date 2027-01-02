package usecase

import (
	"context"
	"fmt"

	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/core/ports"
)

type usagePrice struct {
	repo ports.Repository
	tax  domain.TaxTable
}

// NewUsagePriceUseCase returns the use case that prices usage for Rating from the replicas,
// adding VAT at the rates of the tax table (see domain.TaxTable).
func NewUsagePriceUseCase(repo ports.Repository, tax domain.TaxTable) ports.UsagePriceUseCase {
	return &usagePrice{repo: repo, tax: tax}
}

// QuoteUsage answers the price of the whole quantity, or why Pricing cannot: no usage price (a
// fact about the offering, whoever asks), or a customer not replicated yet (retryable). It never
// guesses a price, like a cart. Campaigns apply as of the usage date, the tier as replicated now.
func (u *usagePrice) QuoteUsage(ctx context.Context, q domain.UsageQuery) (domain.UsageQuote, error) {
	if err := q.Validate(); err != nil {
		return domain.UsageQuote{}, err
	}
	price, found, err := u.repo.GetUsagePrice(ctx, q.OfferingID, q.UsageType)
	if err != nil {
		return domain.UsageQuote{}, err
	}
	if !found {
		return domain.UsageQuote{}, fmt.Errorf("%w: %s / %s", domain.ErrNoUsagePrice, q.OfferingID, q.UsageType)
	}
	tier, found, err := u.repo.GetCustomerTier(ctx, q.CustomerID)
	if err != nil {
		return domain.UsageQuote{}, err
	}
	if !found {
		return domain.UsageQuote{}, fmt.Errorf("%w: %s", domain.ErrCustomerNotReplicated, q.CustomerID)
	}
	region, err := u.repo.GetCustomerCountry(ctx, q.CustomerID)
	if err != nil {
		return domain.UsageQuote{}, err
	}
	campaigns, err := u.repo.GetCampaigns(ctx)
	if err != nil {
		return domain.UsageQuote{}, err
	}
	return domain.QuoteUsage(price, q, tier, region, campaigns, u.tax), nil
}
