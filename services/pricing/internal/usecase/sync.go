package usecase

import (
	"context"

	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/core/ports"
)

type syncCatalog struct{ repo ports.Repository }

// NewSyncCatalogUseCase returns the use case that replicates catalog prices.
func NewSyncCatalogUseCase(repo ports.Repository) ports.SyncCatalogUseCase {
	return &syncCatalog{repo: repo}
}

func (u *syncCatalog) SyncOffering(ctx context.Context, offeringID string, amount float64, currency string) error {
	return u.repo.UpsertPrice(ctx, domain.ListPrice{OfferingID: offeringID, Amount: amount, Currency: currency})
}

type syncCustomer struct{ repo ports.Repository }

// NewSyncCustomerUseCase returns the use case that replicates customer tiers.
func NewSyncCustomerUseCase(repo ports.Repository) ports.SyncCustomerUseCase {
	return &syncCustomer{repo: repo}
}

func (u *syncCustomer) SyncCustomerTier(ctx context.Context, customerID, tier string) error {
	return u.repo.UpsertCustomerTier(ctx, customerID, tier)
}
