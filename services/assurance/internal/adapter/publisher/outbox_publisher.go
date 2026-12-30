// Package publisher records the service's events in the transactional outbox.
package publisher

import (
	"context"
	"encoding/json"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/assurance/internal/adapter/repository"
	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/core/ports"
)

// OutboxPublisher writes events as outbox_events rows on the transaction of the change
// (repository.WriteTx), so the two commit or roll back together. The relay (adapter/worker)
// publishes them to the broker.
type OutboxPublisher struct{}

var (
	_ ports.EventPublisher    = (*OutboxPublisher)(nil)
	_ ports.OrderSLAPublisher = (*OutboxPublisher)(nil)
)

// NewOutboxPublisher returns the outbox writer.
func NewOutboxPublisher() *OutboxPublisher { return &OutboxPublisher{} }

// PublishCreated records evt.troubleticket.created.
func (p *OutboxPublisher) PublishCreated(ctx context.Context, t domain.Ticket) error {
	return p.save(ctx, domain.EvtTicketCreated, toEvent(t))
}

// PublishResolved records evt.troubleticket.resolved.
func (p *OutboxPublisher) PublishResolved(ctx context.Context, t domain.Ticket) error {
	return p.save(ctx, domain.EvtTicketResolved, toEvent(t))
}

// PublishSLABreached records evt.troubleticket.sla.breached.
func (p *OutboxPublisher) PublishSLABreached(ctx context.Context, t domain.Ticket) error {
	return p.save(ctx, domain.EvtTicketSLABreached, toEvent(t))
}

// PublishOrderSLABreached records evt.order.sla.breached.
func (p *OutboxPublisher) PublishOrderSLABreached(ctx context.Context, s domain.OrderSLA) error {
	return p.save(ctx, domain.EvtOrderSLABreached, toOrderSLAEvent(s))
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
