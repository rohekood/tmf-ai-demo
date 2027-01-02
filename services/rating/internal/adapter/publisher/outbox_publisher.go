// Package publisher records the service's events in the transactional outbox.
package publisher

import (
	"context"
	"encoding/json"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/rating/internal/adapter/repository"
	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/core/ports"
)

// OutboxPublisher writes events as outbox_events rows on the transaction of the state change
// (repository.WriteTx), so the two commit or roll back together. The relay (adapter/worker)
// publishes them to the broker.
type OutboxPublisher struct{}

var _ ports.EventPublisher = (*OutboxPublisher)(nil)

// NewOutboxPublisher returns the outbox writer.
func NewOutboxPublisher() *OutboxPublisher { return &OutboxPublisher{} }

// PublishChargeCreated records evt.billing.charge.created.
func (p *OutboxPublisher) PublishChargeCreated(ctx context.Context, c domain.Charge) error {
	return p.save(ctx, RoutingKeyChargeCreated, ChargeCreatedPayload(c))
}

// PublishChargeReversed records evt.billing.charge.reversed: the charge's resource with the
// reversedAt characteristic (set by the use case).
func (p *OutboxPublisher) PublishChargeReversed(ctx context.Context, c domain.Charge) error {
	return p.save(ctx, RoutingKeyChargeReversed, ChargeCreatedPayload(c))
}

// ChargeCreatedPayload is the body of evt.billing.charge.created for c, as stored in the outbox
// row. It is exported so the read API's tests can hold the event to the same field set as the
// resource the API returns for the charge.
func ChargeCreatedPayload(c domain.Charge) []byte {
	// Plain structs of strings: marshalling cannot fail.
	payload, _ := json.Marshal(toChargeCreated(c))
	return payload
}

// save writes one row. Only the acting user and the correlation id are stored: the caller's
// credentials never are (a token at rest in outbox_events could be replayed by anyone with
// database access while it is valid). The relay re-attaches them as the X-User-ID and
// X-Correlation-ID message headers.
func (p *OutboxPublisher) save(ctx context.Context, routingKey string, payload []byte) error {
	tx, err := repository.WriteTx(ctx)
	if err != nil {
		return err
	}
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
