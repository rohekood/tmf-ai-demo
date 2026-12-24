// Package publisher records the service's events in the transactional outbox.
package publisher

import (
	"context"
	"encoding/json"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-catalog/internal/adapter/repository"
	"tmf/services/service-catalog/internal/core/domain"
	"tmf/services/service-catalog/internal/core/ports"
)

// OutboxPublisher writes events as outbox_events rows on the transaction of the state change
// (repository.WriteTx), so the two commit or roll back together. The relay (adapter/worker)
// publishes them to the broker.
type OutboxPublisher struct{}

var _ ports.EventPublisher = (*OutboxPublisher)(nil)

// NewOutboxPublisher returns the outbox writer.
func NewOutboxPublisher() *OutboxPublisher { return &OutboxPublisher{} }

// PublishSpecificationCreated records evt.service.specification.created with the specification.
func (p *OutboxPublisher) PublishSpecificationCreated(ctx context.Context, spec domain.ServiceSpecification) error {
	return p.save(ctx, domain.EvtSpecificationCreated, specificationEvent{Specification: toPayload(spec)})
}

// PublishSpecificationUpdated records evt.service.specification.updated with the specification.
func (p *OutboxPublisher) PublishSpecificationUpdated(ctx context.Context, spec domain.ServiceSpecification) error {
	return p.save(ctx, domain.EvtSpecificationUpdated, specificationEvent{Specification: toPayload(spec)})
}

// PublishSpecificationDeleted records evt.service.specification.deleted with the id.
func (p *OutboxPublisher) PublishSpecificationDeleted(ctx context.Context, id string, deletedAt time.Time) error {
	return p.save(ctx, domain.EvtSpecificationDeleted, deletedEvent{ID: id, DeletedAt: deletedAt.UTC()})
}

// save writes one row. Only the acting user and the correlation id are stored: the caller's
// credentials never are (a token at rest in outbox_events could be replayed by anyone with
// database access while it is valid, GAP-012). The relay re-attaches them as the X-User-ID and
// X-Correlation-ID message headers.
func (p *OutboxPublisher) save(ctx context.Context, routingKey string, event any) error {
	tx, err := repository.WriteTx(ctx)
	if err != nil {
		return err
	}
	// Plain structs of strings, times and slices: marshalling cannot fail.
	payload, _ := json.Marshal(event)
	headers := map[string]string{}
	if user := audituser.FromContext(ctx, ""); user != "" {
		headers[rabbitmq.HeaderUserID] = user
	}
	if id, ok := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); ok && id != "" {
		headers[rabbitmq.HeaderCorrelationID] = id
	}
	storedHeaders, _ := json.Marshal(headers)
	return tx.Create(&repository.OutboxEventModel{
		RoutingKey: routingKey, Payload: payload, Headers: storedHeaders, Status: repository.StatusPending,
	}).Error
}
