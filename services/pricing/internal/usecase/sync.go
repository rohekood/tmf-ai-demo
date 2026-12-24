package usecase

import (
	"context"
	"time"

	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/core/ports"
)

type syncCatalog struct {
	repo      ports.Repository
	repricing ports.RepriceUseCase
}

// NewSyncCatalogUseCase returns the use case that replicates catalog prices.
func NewSyncCatalogUseCase(repo ports.Repository, repricing ports.RepriceUseCase) ports.SyncCatalogUseCase {
	return &syncCatalog{repo: repo, repricing: repricing}
}

func (u *syncCatalog) SyncOffering(ctx context.Context, offeringID string, amount float64, currency, taxCategory string, at time.Time) error {
	if err := u.repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: offeringID, Amount: amount, Currency: currency, TaxCategory: taxCategory, UpdatedAt: at}); err != nil {
		return err
	}
	// Carts that were waiting for this price are priced now.
	return u.repricing.RepriceOfferings(ctx, []string{offeringID})
}

func (u *syncCatalog) RemoveOffering(ctx context.Context, offeringID string, at time.Time) error {
	return u.repo.RemovePrice(ctx, offeringID, at)
}

type syncCustomer struct {
	repo      ports.Repository
	repricing ports.RepriceUseCase
}

// NewSyncCustomerUseCase returns the use case that replicates customer tiers.
func NewSyncCustomerUseCase(repo ports.Repository, repricing ports.RepriceUseCase) ports.SyncCustomerUseCase {
	return &syncCustomer{repo: repo, repricing: repricing}
}

func (u *syncCustomer) SyncCustomerTier(ctx context.Context, customerID, tier string, at time.Time) error {
	if err := u.repo.UpsertCustomerTier(ctx, customerID, tier, at); err != nil {
		return err
	}
	// Carts of this customer that were waiting for the tier are priced now.
	return u.repricing.RepriceCustomer(ctx, customerID)
}

type syncCampaign struct{ repo ports.Repository }

// NewSyncCampaignUseCase returns the use case that replicates campaigns. A campaign never makes
// a pending cart priceable (it only lowers a price), so nothing is repriced when one arrives.
func NewSyncCampaignUseCase(repo ports.Repository) ports.SyncCampaignUseCase {
	return &syncCampaign{repo: repo}
}

func (u *syncCampaign) SyncCampaign(ctx context.Context, campaign domain.Campaign) error {
	return u.repo.UpsertCampaign(ctx, campaign)
}

func (u *syncCampaign) RemoveCampaign(ctx context.Context, campaignID string, at time.Time) error {
	return u.repo.RemoveCampaign(ctx, campaignID, at)
}
