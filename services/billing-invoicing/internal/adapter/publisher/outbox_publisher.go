// Package publisher records the service's events in the transactional outbox.
package publisher

import (
	"context"
	"encoding/json"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// OutboxPublisher writes events as outbox_events rows on the transaction of the state change
// (repository.WriteTx), so the two commit or roll back together. The relay (adapter/worker)
// publishes them to the broker.
type OutboxPublisher struct{}

var _ ports.EventPublisher = (*OutboxPublisher)(nil)

// NewOutboxPublisher returns the outbox writer.
func NewOutboxPublisher() *OutboxPublisher { return &OutboxPublisher{} }

// PublishBillIssued records evt.bill.issued.
func (p *OutboxPublisher) PublishBillIssued(ctx context.Context, b domain.Bill) error {
	return p.save(ctx, rabbitmq.EvtBillIssued, toBillIssued(b))
}

// save writes one row. Only the acting user and the correlation id are stored: the caller's
// credentials never are (a token at rest in outbox_events could be replayed by anyone with
// database access while it is valid). The relay re-attaches them as the X-User-ID and
// X-Correlation-ID message headers.
func (p *OutboxPublisher) save(ctx context.Context, routingKey string, event any) error {
	tx, err := repository.WriteTx(ctx)
	if err != nil {
		return err
	}
	// Plain structs of strings: marshalling cannot fail.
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
