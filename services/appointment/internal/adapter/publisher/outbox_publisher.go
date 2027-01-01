// Package publisher records the service's events in the transactional outbox.
package publisher

import (
	"context"
	"encoding/json"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

// OutboxPublisher writes events as outbox_events rows on the transaction of the state change
// (repository.WriteTx), so the two commit or roll back together. The relay (adapter/worker)
// publishes them to the broker.
type OutboxPublisher struct{}

var _ ports.EventPublisher = (*OutboxPublisher)(nil)

// NewOutboxPublisher returns the outbox writer.
func NewOutboxPublisher() *OutboxPublisher { return &OutboxPublisher{} }

// PublishAppointmentBooked records evt.appointment.booked.
func (p *OutboxPublisher) PublishAppointmentBooked(ctx context.Context, a domain.Appointment) error {
	return p.save(ctx, domain.EvtAppointmentBooked, toAppointment(a))
}

// PublishWorkOrderCreated records evt.workorder.created.
func (p *OutboxPublisher) PublishWorkOrderCreated(ctx context.Context, w domain.WorkOrder) error {
	return p.save(ctx, domain.EvtWorkOrderCreated, toWorkOrder(w))
}

// PublishWorkOrderCompleted records evt.workorder.completed.
func (p *OutboxPublisher) PublishWorkOrderCompleted(ctx context.Context, w domain.WorkOrder) error {
	return p.save(ctx, domain.EvtWorkOrderCompleted, toWorkOrder(w))
}

// PublishAppointmentCancelled records evt.appointment.cancelled.
func (p *OutboxPublisher) PublishAppointmentCancelled(ctx context.Context, a domain.Appointment) error {
	return p.save(ctx, domain.EvtAppointmentCancelled, toAppointment(a))
}

// PublishAppointmentCancelledAnonymised records evt.appointment.cancelled of a visit cancelled by a
// customer erase, without the customer, order and place.
func (p *OutboxPublisher) PublishAppointmentCancelledAnonymised(ctx context.Context, a domain.Appointment) error {
	return p.save(ctx, domain.EvtAppointmentCancelled, toAnonymisedAppointment(a))
}

// PublishWorkOrderCancelledAnonymised records evt.workorder.cancelled of a visit cancelled by a
// customer erase, without the product order.
func (p *OutboxPublisher) PublishWorkOrderCancelledAnonymised(ctx context.Context, w domain.WorkOrder) error {
	return p.save(ctx, domain.EvtWorkOrderCancelled, toAnonymisedWorkOrder(w))
}

// PublishAppointmentRescheduled records evt.appointment.rescheduled, with the slot it left.
func (p *OutboxPublisher) PublishAppointmentRescheduled(ctx context.Context, a, previous domain.Appointment) error {
	return p.save(ctx, domain.EvtAppointmentRescheduled, toRescheduled(a, previous))
}

// PublishWorkOrderCancelled records evt.workorder.cancelled.
func (p *OutboxPublisher) PublishWorkOrderCancelled(ctx context.Context, w domain.WorkOrder) error {
	return p.save(ctx, domain.EvtWorkOrderCancelled, toWorkOrder(w))
}

// PublishWorkOrderRescheduled records evt.workorder.rescheduled.
func (p *OutboxPublisher) PublishWorkOrderRescheduled(ctx context.Context, w domain.WorkOrder) error {
	return p.save(ctx, domain.EvtWorkOrderRescheduled, toWorkOrder(w))
}

// PublishWorkOrderAssigned records evt.workorder.assigned, with the technician it left.
func (p *OutboxPublisher) PublishWorkOrderAssigned(ctx context.Context, w domain.WorkOrder, previousTechnicianID string) error {
	return p.save(ctx, domain.EvtWorkOrderAssigned, toAssigned(w, previousTechnicianID))
}

// PublishAppointmentReassigned records evt.appointment.reassigned, with the technician it left.
func (p *OutboxPublisher) PublishAppointmentReassigned(ctx context.Context, a, previous domain.Appointment) error {
	return p.save(ctx, domain.EvtAppointmentReassigned, toRescheduled(a, previous))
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
