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

func (u *syncCatalog) SyncOffering(ctx context.Context, price domain.ListPrice) error {
	if err := u.repo.UpsertPrice(ctx, price); err != nil {
		return err
	}
	// Carts that were waiting for this price are priced now.
	return u.repricing.RepriceOfferings(ctx, []string{price.OfferingID})
}

func (u *syncCatalog) RemoveOffering(ctx context.Context, offeringID string, at time.Time) error {
	return u.repo.RemovePrice(ctx, offeringID, at)
}

func (u *syncCatalog) SyncUsagePrices(ctx context.Context, offeringID string, prices []domain.UsagePrice, at time.Time) error {
	return u.repo.UpsertUsagePrices(ctx, offeringID, prices, at)
}

func (u *syncCatalog) RemoveUsagePrices(ctx context.Context, offeringID string, at time.Time) error {
	return u.repo.RemoveUsagePrices(ctx, offeringID, at)
}

type syncCustomer struct {
	repo      ports.Repository
	repricing ports.RepriceUseCase
}

// NewSyncCustomerUseCase returns the use case that replicates customer tiers.
func NewSyncCustomerUseCase(repo ports.Repository, repricing ports.RepriceUseCase) ports.SyncCustomerUseCase {
	return &syncCustomer{repo: repo, repricing: repricing}
}

func (u *syncCustomer) SyncCustomerTier(ctx context.Context, customerID, tier, country string, at time.Time) error {
	if err := u.repo.UpsertCustomerTier(ctx, customerID, tier, country, at); err != nil {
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
