package handler_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"
	"tmf/services/product-catalog-management/internal/usecase/offering"
)

// A republish writes one evt.catalog.offering.updated per offering into the real outbox, carrying
// the stored usage prices and a lastUpdate newer than the stored one (a replica keeps an event
// only when it is newer than its row).
func TestRepublishOfferings_WritesTheOutboxEventsWithAFreshLastUpdate(t *testing.T) {
	require.NoError(t, sharedDB.AutoMigrate(&repository.OutboxEventModel{}, &repository.ProductOfferingModel{}))
	sharedDB.Exec("TRUNCATE TABLE product_offerings CASCADE")
	sharedDB.Exec("DELETE FROM outbox_event_models")

	repo := repository.NewProductOfferingRepo(sharedDB)
	old := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Millisecond)
	withUsage := &domain.ProductOffering{ID: "off-metered", Name: "Metered", LifecycleStatus: "Active", IsSellable: true, LastUpdate: old,
		ProductOfferingPrice: []domain.ProductOfferingPrice{{PriceType: "usage", UnitOfMeasure: "data-mb", Price: domain.Money{Value: 0.02, Unit: "EUR"}}}}
	flat := &domain.ProductOffering{ID: "off-flat", Name: "Flat", LifecycleStatus: "Active", IsSellable: true, LastUpdate: old,
		ProductOfferingPrice: []domain.ProductOfferingPrice{{PriceType: "recurring", Price: domain.Money{Value: 9, Unit: "EUR"}}}}
	require.NoError(t, seed(t, func(ctx context.Context) error {
		if err := repo.Create(ctx, withUsage); err != nil {
			return err
		}
		return repo.Create(ctx, flat)
	}))

	uc := offering.NewRepublishProductOfferingsUseCase(repo, publisher.NewOutboxPublisher(sharedDB), repository.NewTransactionManager(sharedDB))

	res, err := uc.Execute(context.Background(), ports.RepublishProductOfferingsInput{UsagePricesOnly: true})

	require.NoError(t, err)
	assert.Equal(t, 1, res.Republished)
	var events []repository.OutboxEventModel
	// Only this test's updated events (ids off-*): other tests leave their own rows in the shared outbox.
	require.NoError(t, sharedDB.Where("routing_key = ? AND payload::text LIKE ?", "evt.catalog.offering.updated", "%off-%").Find(&events).Error)
	require.Len(t, events, 1)
	assert.Equal(t, "evt.catalog.offering.updated", events[0].RoutingKey)
	var ev domain.ProductOfferingUpdatedEvent
	require.NoError(t, json.Unmarshal(events[0].Payload, &ev))
	assert.Equal(t, withUsage.ID, ev.ProductOffering.ID)
	require.Len(t, ev.ProductOffering.ProductOfferingPrice, 1)
	assert.Equal(t, "usage", ev.ProductOffering.ProductOfferingPrice[0].PriceType)
	assert.True(t, ev.ProductOffering.LastUpdate.After(old), "lastUpdate %v must be newer than %v", ev.ProductOffering.LastUpdate, old)
	stored, err := repo.Get(context.Background(), withUsage.ID)
	require.NoError(t, err)
	assert.True(t, stored.LastUpdate.After(old), "the stored row moves with the event")
	untouched, err := repo.Get(context.Background(), flat.ID)
	require.NoError(t, err)
	assert.True(t, untouched.LastUpdate.Equal(old))
}
