package publisher

import (
	"context"
	"encoding/json"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"

	"gorm.io/gorm"
)

type OutboxPublisher struct {
	db *gorm.DB
}

func NewOutboxPublisher(db *gorm.DB) *OutboxPublisher {
	return &OutboxPublisher{db: db}
}

func (p *OutboxPublisher) saveEvent(ctx context.Context, routingKey string, event any) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}

	// Store identity only. The caller's Authorization bearer token is deliberately never
	// persisted: a user JWT at rest in outbox_events could be replayed by anyone with DB access
	// while it is valid (GAP-012). Downstream consumers of catalog events need the acting
	// user (the "user" header), not the credential.
	headers := make(map[string]string)
	// Using hardcoded keys as domain constants might not be exported similarly
	if user, ok := ctx.Value("user").(string); ok {
		headers["user"] = user
	}
	if user, ok := ctx.Value(domain.UserContextKey).(string); ok {
		headers["user"] = user
	}

	headerBytes, _ := json.Marshal(headers) // a map[string]string always marshals

	outboxEvent := &repository.OutboxEventModel{
		RoutingKey: routingKey,
		Payload:    payload,
		Headers:    headerBytes,
		Status:     repository.StatusPending,
	}

	tx, err := repository.WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Create(outboxEvent).Error
}

func (p *OutboxPublisher) PublishCatalogCreated(ctx context.Context, event domain.CatalogCreatedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.catalog.created", event)
}

func (p *OutboxPublisher) PublishCategoryCreated(ctx context.Context, event domain.CategoryCreatedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.category.created", event)
}

func (p *OutboxPublisher) PublishProductSpecificationCreated(ctx context.Context, event domain.ProductSpecificationCreatedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.specification.created", event)
}

func (p *OutboxPublisher) PublishProductOfferingCreated(ctx context.Context, event domain.ProductOfferingCreatedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.offering.created", event)
}

func (p *OutboxPublisher) PublishCatalogUpdated(ctx context.Context, event domain.CatalogUpdatedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.catalog.updated", event)
}

func (p *OutboxPublisher) PublishCatalogDeleted(ctx context.Context, event domain.CatalogDeletedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.catalog.deleted", event)
}

func (p *OutboxPublisher) PublishCategoryUpdated(ctx context.Context, event domain.CategoryUpdatedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.category.updated", event)
}

func (p *OutboxPublisher) PublishCategoryDeleted(ctx context.Context, event domain.CategoryDeletedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.category.deleted", event)
}

func (p *OutboxPublisher) PublishProductSpecificationUpdated(ctx context.Context, event domain.ProductSpecificationUpdatedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.specification.updated", event)
}

func (p *OutboxPublisher) PublishProductSpecificationDeleted(ctx context.Context, event domain.ProductSpecificationDeletedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.specification.deleted", event)
}

func (p *OutboxPublisher) PublishProductOfferingUpdated(ctx context.Context, event domain.ProductOfferingUpdatedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.offering.updated", event)
}

func (p *OutboxPublisher) PublishProductOfferingDeleted(ctx context.Context, event domain.ProductOfferingDeletedEvent) error {
	return p.saveEvent(ctx, "evt.catalog.offering.deleted", event)
}
