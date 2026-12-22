package publisher_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"

	"github.com/stretchr/testify/assert"
)

func TestOutboxPublisher_Events(t *testing.T) {
	pub := publisher.NewOutboxPublisher(sharedDB)
	ctx := context.WithValue(context.Background(), domain.UserContextKey, "testuser")

	tests := []struct {
		name       string
		action     func(ctx context.Context) error
		routingKey string
	}{
		{
			name: "PublishCatalogCreated",
			action: func(ctx context.Context) error {
				return pub.PublishCatalogCreated(ctx, domain.CatalogCreatedEvent{Catalog: &domain.Catalog{ID: "cat1"}})
			},
			routingKey: "evt.catalog.catalog.created",
		},
		{
			name: "PublishCategoryCreated",
			action: func(ctx context.Context) error {
				return pub.PublishCategoryCreated(ctx, domain.CategoryCreatedEvent{Category: &domain.Category{ID: "cat1"}})
			},
			routingKey: "evt.catalog.category.created",
		},
		{
			name: "PublishProductSpecificationCreated",
			action: func(ctx context.Context) error {
				return pub.PublishProductSpecificationCreated(ctx, domain.ProductSpecificationCreatedEvent{ProductSpecification: &domain.ProductSpecification{ID: "spec1"}})
			},
			routingKey: "evt.catalog.specification.created",
		},
		{
			name: "PublishProductOfferingCreated",
			action: func(ctx context.Context) error {
				return pub.PublishProductOfferingCreated(ctx, domain.ProductOfferingCreatedEvent{ProductOffering: &domain.ProductOffering{ID: "off1"}})
			},
			routingKey: "evt.catalog.offering.created",
		},
		{
			name: "PublishCatalogUpdated",
			action: func(ctx context.Context) error {
				return pub.PublishCatalogUpdated(ctx, domain.CatalogUpdatedEvent{Catalog: &domain.Catalog{ID: "cat1"}})
			},
			routingKey: "evt.catalog.catalog.updated",
		},
		{
			name: "PublishCatalogDeleted",
			action: func(ctx context.Context) error {
				return pub.PublishCatalogDeleted(ctx, domain.CatalogDeletedEvent{ID: "cat1"})
			},
			routingKey: "evt.catalog.catalog.deleted",
		},
		{
			name: "PublishCategoryUpdated",
			action: func(ctx context.Context) error {
				return pub.PublishCategoryUpdated(ctx, domain.CategoryUpdatedEvent{Category: &domain.Category{ID: "cat1"}})
			},
			routingKey: "evt.catalog.category.updated",
		},
		{
			name: "PublishCategoryDeleted",
			action: func(ctx context.Context) error {
				return pub.PublishCategoryDeleted(ctx, domain.CategoryDeletedEvent{ID: "cat1"})
			},
			routingKey: "evt.catalog.category.deleted",
		},
		{
			name: "PublishProductSpecificationUpdated",
			action: func(ctx context.Context) error {
				return pub.PublishProductSpecificationUpdated(ctx, domain.ProductSpecificationUpdatedEvent{ProductSpecification: &domain.ProductSpecification{ID: "spec1"}})
			},
			routingKey: "evt.catalog.specification.updated",
		},
		{
			name: "PublishProductSpecificationDeleted",
			action: func(ctx context.Context) error {
				return pub.PublishProductSpecificationDeleted(ctx, domain.ProductSpecificationDeletedEvent{ID: "spec1"})
			},
			routingKey: "evt.catalog.specification.deleted",
		},
		{
			name: "PublishProductOfferingUpdated",
			action: func(ctx context.Context) error {
				return pub.PublishProductOfferingUpdated(ctx, domain.ProductOfferingUpdatedEvent{ProductOffering: &domain.ProductOffering{ID: "off1"}})
			},
			routingKey: "evt.catalog.offering.updated",
		},
		{
			name: "PublishProductOfferingDeleted",
			action: func(ctx context.Context) error {
				return pub.PublishProductOfferingDeleted(ctx, domain.ProductOfferingDeletedEvent{ID: "off1"})
			},
			routingKey: "evt.catalog.offering.deleted",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Count existing outbox events
			var initialCount int64
			sharedDB.Model(&repository.OutboxEventModel{}).Count(&initialCount)

			err := inTx(ctx, tc.action)
			assert.NoError(t, err)

			var finalCount int64
			sharedDB.Model(&repository.OutboxEventModel{}).Count(&finalCount)

			assert.Equal(t, initialCount+1, finalCount)

			// Get the newly created record
			var ev repository.OutboxEventModel
			sharedDB.Order("created_at desc").First(&ev)

			assert.Equal(t, tc.routingKey, ev.RoutingKey)
			assert.Equal(t, repository.StatusPending, ev.Status)
		})
	}
}

// TestOutboxPublisher_OfferingPayloadMatchesContractFixture pins the payload the catalog
// publishes for an offering event to the fixture the shopping-cart's tests consume
// (testdata/contracts/catalog/offering.created.json): if this payload changes, the cart's
// test fails too.
func TestOutboxPublisher_OfferingPayloadMatchesContractFixture(t *testing.T) {
	fixture, err := os.ReadFile("../../../../../testdata/contracts/catalog/offering.created.json")
	assert.NoError(t, err)

	var event domain.ProductOfferingCreatedEvent
	assert.NoError(t, json.Unmarshal(fixture, &event))

	pub := publisher.NewOutboxPublisher(sharedDB)
	assert.NoError(t, inTx(context.Background(), func(ctx context.Context) error { return pub.PublishProductOfferingCreated(ctx, event) }))

	var ev repository.OutboxEventModel
	sharedDB.Order("created_at desc").First(&ev)
	assert.Equal(t, "evt.catalog.offering.created", ev.RoutingKey)
	assert.JSONEq(t, string(fixture), string(ev.Payload))
}
