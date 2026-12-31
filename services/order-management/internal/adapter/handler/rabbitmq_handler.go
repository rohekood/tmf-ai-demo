// Package handler adapts RabbitMQ commands to the order use cases.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/core/domain"
	"tmf/services/order-management/internal/core/ports"
)

// OrderHandler consumes the commands Order Management serves.
type OrderHandler struct{ uc ports.OrderUseCase }

// NewOrderHandler wires the handler to its use case.
func NewOrderHandler(uc ports.OrderUseCase) *OrderHandler { return &OrderHandler{uc: uc} }

// HandleCreate handles cmd.order.management.create: the cart payload plus the sagaId. A payload
// that can never be processed is dead-lettered (rabbitmq.Permanent) instead of retried; any other
// failure is returned so the message is redelivered (the create is idempotent per sagaId).
func (h *OrderHandler) HandleCreate(ctx context.Context, payload []byte) error {
	var cmd struct {
		SagaID     string `json:"sagaId"`
		CartID     string `json:"cartId"`
		ID         string `json:"id"`
		CustomerID string `json:"customerId"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return rabbitmq.Permanent(err)
	}
	// POCV sends the cart as the shopping cart service serialises it (the cart's own id is "id")
	// plus the sagaId; docs/interfaces/order-management.json names it cartId, which wins.
	cartID := cmd.CartID
	if cartID == "" {
		cartID = cmd.ID
	}
	err := h.uc.CreateOrder(ctx, domain.CreateCommand{
		SagaID: cmd.SagaID, CartID: cartID, CustomerID: cmd.CustomerID, Cart: payload,
	})
	if errors.Is(err, domain.ErrInvalidCommand) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// HandleHold handles cmd.order.management.hold: the cart payload, the sagaId and the credit
// referral (its reasons) of a checkout whose credit check was referred. Failures are classified as
// for HandleCreate (the hold is idempotent per sagaId).
func (h *OrderHandler) HandleHold(ctx context.Context, payload []byte) error {
	var cmd struct {
		SagaID         string `json:"sagaId"`
		CartID         string `json:"cartId"`
		ID             string `json:"id"`
		CustomerID     string `json:"customerId"`
		CreditReferral struct {
			Reasons []string `json:"reasons"`
		} `json:"creditReferral"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return rabbitmq.Permanent(err)
	}
	cartID := cmd.CartID
	if cartID == "" {
		cartID = cmd.ID
	}
	err := h.uc.HoldOrder(ctx, domain.HoldCommand{
		CreateCommand: domain.CreateCommand{SagaID: cmd.SagaID, CartID: cartID, CustomerID: cmd.CustomerID, Cart: payload},
		Reasons:       cmd.CreditReferral.Reasons,
	})
	if errors.Is(err, domain.ErrInvalidCommand) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// HandleReview handles cmd.order.management.review {orderId, decision, reason?}: the operator's
// decision on a held order. A command that can never be processed (not JSON, an orderId that is not
// a UUID, a decision other than approved/rejected, an order this service does not know) is
// dead-lettered; any other failure is returned so the message is redelivered (a review is idempotent).
func (h *OrderHandler) HandleReview(ctx context.Context, payload []byte) error {
	var cmd struct {
		OrderID  string `json:"orderId"`
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := h.uc.ReviewOrder(ctx, domain.ReviewCommand{OrderID: cmd.OrderID, Decision: cmd.Decision, Reason: cmd.Reason})
	if errors.Is(err, domain.ErrInvalidCommand) || errors.Is(err, domain.ErrNotFound) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// HandleSagaStatusChanged handles evt.order.saga.status.changed (docs/interfaces/saga.json): only
// COMPLETED matters, and only with the orderId the saga records once this service created the order.
// A payload that can never be processed (not JSON, a COMPLETED event whose orderId is not a UUID, an
// order this service does not know) is dead-lettered; any other failure is returned so the message
// is redelivered (completing is idempotent).
func (h *OrderHandler) HandleSagaStatusChanged(ctx context.Context, payload []byte) error {
	var evt struct {
		Status  string `json:"status"`
		OrderID string `json:"orderId"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	if evt.Status != sagaStatusCompleted {
		return nil
	}
	err := h.uc.CompleteOrder(ctx, domain.CompleteCommand{OrderID: evt.OrderID})
	if errors.Is(err, domain.ErrInvalidCommand) || errors.Is(err, domain.ErrNotFound) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// sagaStatusCompleted is the evt.order.saga.status.changed status that completes an order.
const sagaStatusCompleted = "COMPLETED"

// HandleServiceOrderStateChanged handles evt.service.order.state.changed (docs/interfaces/service-ordering.json,
// published by Service Ordering to ex.domain.service): the state of the service order of a product
// order (its orderId, else its externalId, is the product order id). A payload that can never be processed (not JSON, ids that are not
// UUIDs, an unknown state, no orderDate, a product order this service does not know) is dead-lettered;
// any other failure is returned so the message is redelivered (recording is idempotent).
func (h *OrderHandler) HandleServiceOrderStateChanged(ctx context.Context, payload []byte) error {
	var evt struct {
		ServiceOrder struct {
			ID                 string     `json:"id"`
			ExternalID         string     `json:"externalId"`
			OrderID            string     `json:"orderId"`
			State              string     `json:"state"`
			Reason             string     `json:"reason"`
			CancellationReason string     `json:"cancellationReason"`
			OrderDate          time.Time  `json:"orderDate"`
			StartDate          *time.Time `json:"startDate"`
			CompletionDate     *time.Time `json:"completionDate"`
			CancellationDate   *time.Time `json:"cancellationDate"`
			NothingToFulfil    bool       `json:"nothingToFulfil"`
		} `json:"serviceOrder"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	so := evt.ServiceOrder
	// The event's date is the latest one it carries; the dates a state has are the ones before it.
	at := so.OrderDate
	for _, d := range []*time.Time{so.StartDate, so.CompletionDate, so.CancellationDate} {
		if d != nil && d.After(at) {
			at = *d
		}
	}
	reason := so.Reason
	if reason == "" {
		reason = so.CancellationReason
	}
	// The product order is the service order's orderId; an order without one (REST, or an older
	// event) is the product order's own, and its externalId is the product order id. A retry of a
	// failed service order has an externalId of its own (<orderId>:retry:<ticketId>).
	productOrderID := so.OrderID
	if productOrderID == "" {
		productOrderID = so.ExternalID
	}
	err := h.uc.RecordFulfilment(ctx, domain.FulfilmentCommand{
		ServiceOrderID: so.ID, OrderID: productOrderID, State: so.State, Reason: reason, At: at, NothingToFulfil: so.NothingToFulfil,
	})
	if errors.Is(err, domain.ErrInvalidCommand) || errors.Is(err, domain.ErrNotFound) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// HandleWorkOrderCompleted handles evt.workorder.completed {workOrder: {id, state, appointmentId,
// productOrderId, completionDate}} from Appointment and Work Force Management: the installation
// visit of the product order is recorded. A payload that can never be processed (not JSON, a work
// order id that is no UUID, a state other than completed, no date) or that names an unknown
// product order is dead-lettered; any other failure is returned so the message is redelivered.
func (h *OrderHandler) HandleWorkOrderCompleted(ctx context.Context, payload []byte) error {
	var evt struct {
		WorkOrder struct {
			ID             string    `json:"id"`
			State          string    `json:"state"`
			AppointmentID  string    `json:"appointmentId"`
			ProductOrderID string    `json:"productOrderId"`
			CompletionDate time.Time `json:"completionDate"`
		} `json:"workOrder"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	wo := evt.WorkOrder
	err := h.uc.RecordInstallation(ctx, domain.InstallationCommand{
		WorkOrderID: wo.ID, AppointmentID: wo.AppointmentID, OrderID: wo.ProductOrderID, State: wo.State, CompletedAt: wo.CompletionDate,
	})
	if errors.Is(err, domain.ErrInvalidCommand) || errors.Is(err, domain.ErrNotFound) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// HandleCancel handles cmd.order.management.cancel {sagaId, orderId, reason}. A payload that can
// never be processed (not JSON, sagaId not a UUID) is dead-lettered like a create; any other
// failure is returned so the message is redelivered (the cancel is idempotent).
func (h *OrderHandler) HandleCancel(ctx context.Context, payload []byte) error {
	var cmd struct {
		SagaID  string `json:"sagaId"`
		OrderID string `json:"orderId"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := h.uc.CancelOrder(ctx, domain.CancelCommand{SagaID: cmd.SagaID, OrderID: cmd.OrderID, Reason: cmd.Reason})
	if errors.Is(err, domain.ErrInvalidCommand) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// The troubleTicket of evt.troubleticket.resolved that decides a credit review: a ticket Assurance
// opened for a held order (source orderHeld) whose resolutionCode is the decision.
const sourceOrderHeld = "orderHeld"

// HandleTicketResolved handles evt.troubleticket.resolved (docs/interfaces/assurance.json, published
// by Assurance to ex.domain.assurance). The credit review ticket of a held order resolved with
// resolutionCode approved or rejected is the review decision: it is applied through the review use
// case, directly (no command is published to the service's own queue first). Any other ticket, and
// an orderHeld ticket resolved with another code, changes nothing and is only logged (the order
// stays held). The use case is idempotent per order: a redelivery, or a ticket for an order already
// reviewed or cancelled, applies nothing and is answered already_applied or conflict, not an error.
// A payload that can never be processed (not JSON, no ticket id, an orderId that is no UUID, an
// order this service does not know) is dead-lettered; any other failure is returned so the message
// is redelivered.
//
// The review is a write of the system: the event's X-User-ID is the operator who resolved the ticket
// in Assurance, and neither the audit trail nor the answer carries it.
func (h *OrderHandler) HandleTicketResolved(ctx context.Context, payload []byte) error {
	var evt struct {
		TroubleTicket struct {
			ID             string `json:"id"`
			Source         string `json:"source"`
			OrderID        string `json:"orderId"`
			ResolutionCode string `json:"resolutionCode"`
		} `json:"troubleTicket"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	t := evt.TroubleTicket
	if t.ID == "" {
		return rabbitmq.Permanent(errors.New("evt.troubleticket.resolved without a troubleTicket id"))
	}
	if t.Source != sourceOrderHeld {
		return nil
	}
	if t.ResolutionCode != domain.DecisionApproved && t.ResolutionCode != domain.DecisionRejected {
		slog.WarnContext(ctx, "held order's ticket resolved without a review decision: the order stays held",
			"ticketId", t.ID, "orderId", t.OrderID, "resolutionCode", t.ResolutionCode)
		return nil
	}
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, "")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, "")
	err := h.uc.ReviewOrder(ctx, domain.ReviewCommand{
		OrderID: t.OrderID, Decision: t.ResolutionCode, Reason: fmt.Sprintf("assurance ticket %s", t.ID),
	})
	if errors.Is(err, domain.ErrInvalidCommand) || errors.Is(err, domain.ErrNotFound) {
		return rabbitmq.Permanent(err)
	}
	return err
}
