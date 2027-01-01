// Package publisher records the service's events in the transactional outbox.
package publisher

import (
	"context"
	"encoding/json"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/core/ports"
)

// OutboxPublisher writes events as outbox_events rows on the transaction of the state change
// (repository.WriteTx), so the two commit or roll back together. The relay (adapter/worker)
// publishes them to the broker.
type OutboxPublisher struct{}

var _ ports.EventPublisher = (*OutboxPublisher)(nil)

// NewOutboxPublisher returns the outbox writer.
func NewOutboxPublisher() *OutboxPublisher { return &OutboxPublisher{} }

// PublishStateChanged records evt.service.order.state.changed.
func (p *OutboxPublisher) PublishStateChanged(ctx context.Context, o domain.Order, previous string) error {
	return p.save(ctx, domain.EvtServiceOrderStateChanged, toEvent(o, previous))
}

// PublishResourceCreate records cmd.resource.order.create, the resource order of one RFS item.
func (p *OutboxPublisher) PublishResourceCreate(ctx context.Context, r domain.ResourceRequest) error {
	return p.save(ctx, domain.CmdResourceOrderCreate, toResourceCreate(r))
}

// PublishResourceCancel records cmd.resource.order.cancel, which gives back what the resource order
// of r holds.
func (p *OutboxPublisher) PublishResourceCancel(ctx context.Context, r domain.ResourceRequest, reason string) error {
	return p.save(ctx, domain.CmdResourceOrderCancel, toResourceCancel(r, reason))
}

// PublishActivationCreate records cmd.service.activation.create, the activation of one RFS item.
func (p *OutboxPublisher) PublishActivationCreate(ctx context.Context, a domain.Activation) error {
	return p.save(ctx, domain.CmdServiceActivationCreate, toActivationCreate(a))
}

// PublishDeactivationCreate records cmd.service.deactivation.create, the take-down of one RFS item.
func (p *OutboxPublisher) PublishDeactivationCreate(ctx context.Context, a domain.Activation) error {
	return p.save(ctx, domain.CmdServiceDeactivationCreate, toDeactivationCreate(a))
}

// PublishCompensationAlert records evt.service.order.jeopardy.alert.created, the TMF641
// ServiceOrderJeopardyAlert of a compensating deactivation that failed or was abandoned.
func (p *OutboxPublisher) PublishCompensationAlert(ctx context.Context, c domain.Compensation) error {
	return p.save(ctx, domain.EvtServiceOrderJeopardyAlert, toJeopardyAlert(c))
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
	user := audituser.FromContext(ctx, "")
	// A transaction that acts as the system (the order of an erased customer, PERSONAL_DATA.md 4.8)
	// relays no user, whatever user the message that started it carried.
	var acting string
	if err := tx.Raw("SELECT COALESCE(current_setting('app.current_user', true), '')").Scan(&acting).Error; err != nil {
		return err
	}
	if user != "" && acting != repository.SystemUser {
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
