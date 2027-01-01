// Package usecase implements the Order Management use cases.
package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/core/domain"
	"tmf/services/order-management/internal/core/ports"
)

type orderUseCase struct {
	repo     ports.Repository
	products ports.ProductDirectory
	now      func() time.Time
}

// Option configures the order use case.
type Option func(*orderUseCase)

// WithProductDirectory sets the Product Inventory port a termination reads the product from.
// Without it a termination is refused with domain.ErrTerminationUnavailable.
func WithProductDirectory(p ports.ProductDirectory) Option {
	return func(u *orderUseCase) { u.products = p }
}

// NewOrderUseCase returns the order use case over repo.
func NewOrderUseCase(repo ports.Repository, opts ...Option) ports.OrderUseCase {
	u := &orderUseCase{repo: repo, now: time.Now}
	for _, o := range opts {
		o(u)
	}
	return u
}

func (u *orderUseCase) CreateOrder(ctx context.Context, cmd domain.CreateCommand) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	order := domain.NewOrder(cmd, u.now())
	_, err := u.repo.CreateOrder(ctx, order, func(o domain.ProductOrder) domain.OutboxEvent {
		return createdEvent(o, u.now())
	})
	return err
}

// createdEvent is the reply POCV waits for: the command's sagaId echoed and the order's UUID, plus
// the order's customerId (additive: POCV reads the first two; Customer Engagement notifies the customer).
func createdEvent(order domain.ProductOrder, now time.Time) domain.OutboxEvent {
	// Marshalling a map of strings cannot fail.
	payload, _ := json.Marshal(map[string]string{"sagaId": order.SagaID, "orderId": order.ID, "customerId": order.CustomerID})
	return domain.OutboxEvent{
		ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementCreated, Payload: payload,
		Status: domain.OutboxStatusPending, CreatedAt: now.UTC(),
	}
}

func (u *orderUseCase) HoldOrder(ctx context.Context, cmd domain.HoldCommand) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	order := domain.NewHeldOrder(cmd, u.now())
	reasons := cmd.Reasons
	if reasons == nil {
		reasons = []string{}
	}
	_, err := u.repo.CreateOrder(ctx, order, func(o domain.ProductOrder) domain.OutboxEvent {
		// Marshalling strings and a string list cannot fail.
		payload, _ := json.Marshal(map[string]any{"sagaId": o.SagaID, "orderId": o.ID, "customerId": o.CustomerID, "reasons": reasons})
		return domain.OutboxEvent{
			ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementHeld, Payload: payload,
			Status: domain.OutboxStatusPending, CreatedAt: u.now().UTC(),
		}
	})
	return err
}

func (u *orderUseCase) ReviewOrder(ctx context.Context, cmd domain.ReviewCommand) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	now := u.now()
	return u.repo.ReviewOrder(ctx, cmd.OrderID, cmd.Decision, now, func(o domain.ProductOrder, result string) domain.OutboxEvent {
		return reviewedEvent(o, cmd, result, now)
	})
}

// reviewedEvent is the answer to a review: the order's saga, id and customerId (additive), the decision and what came of it.
func reviewedEvent(order domain.ProductOrder, cmd domain.ReviewCommand, result string, now time.Time) domain.OutboxEvent {
	body := map[string]string{"sagaId": order.SagaID, "orderId": order.ID, "customerId": order.CustomerID, "decision": cmd.Decision, "result": result}
	if cmd.Reason != "" {
		body["reason"] = cmd.Reason
	}
	// Marshalling a map of strings cannot fail.
	payload, _ := json.Marshal(body)
	return domain.OutboxEvent{
		ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementReviewed, Payload: payload,
		Status: domain.OutboxStatusPending, CreatedAt: now.UTC(),
	}
}

func (u *orderUseCase) CancelOrder(ctx context.Context, cmd domain.CancelCommand) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	// An orderId that is no UUID cannot name an order and would fail the uuid column's cast: look
	// up the nil UUID instead, which no order has, so it is answered not_found like any unknown id.
	lookup := cmd.OrderID
	if _, err := uuid.Parse(lookup); err != nil {
		lookup = uuid.Nil.String()
	}
	now := u.now()
	return u.repo.CancelOrder(ctx, lookup, now, func(order domain.ProductOrder, result string) domain.OutboxEvent {
		return cancelledEvent(cmd.SagaID, cmd.OrderID, order.CustomerID, result, "", now)
	})
}

func (u *orderUseCase) RequestCancel(ctx context.Context, req domain.CancelRequest) (string, error) {
	// An id that is no UUID names no order (and would fail the uuid column's cast).
	if _, err := uuid.Parse(req.OrderID); err != nil {
		return "", domain.ErrNotFound
	}
	now := u.now()
	return u.repo.RequestCancel(ctx, req.OrderID, now, func(order domain.ProductOrder, result string) domain.OutboxEvent {
		return cancelledEvent(order.SagaID, order.ID, order.CustomerID, result, req.Reason, now)
	})
}

// cancelledEvent is evt.order.management.cancelled: the saga and order ids (the command's echoed, or
// the order's own for an API cancel), the order's customerId (additive; empty for an unknown order),
// the result and, for an API cancel that gave one, the reason (additive).
func cancelledEvent(sagaID, orderID, customerID, result, reason string, now time.Time) domain.OutboxEvent {
	body := map[string]string{"sagaId": sagaID, "orderId": orderID, "customerId": customerID, "result": result}
	if reason != "" {
		body["reason"] = reason
	}
	// Marshalling a map of strings cannot fail.
	payload, _ := json.Marshal(body)
	return domain.OutboxEvent{
		ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementCancelled, Payload: payload,
		Status: domain.OutboxStatusPending, CreatedAt: now.UTC(),
	}
}

func (u *orderUseCase) CompleteOrder(ctx context.Context, cmd domain.CompleteCommand) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	now := u.now()
	result, err := u.repo.CompleteOrder(ctx, cmd.OrderID, now, func(o domain.ProductOrder) domain.OutboxEvent {
		return completedEvent(o, now)
	})
	if err != nil {
		return err
	}
	if result != domain.CompleteResultCompleted {
		// A redelivery (already completed) or an order cancelled before its saga completed: no
		// event, the first one (if any) stands.
		slog.Warn("order not completed again", "orderId", cmd.OrderID, "result", result)
	}
	return nil
}

// completedEvent is evt.order.management.completed: the order's identity, the saga that created it,
// and what Product Inventory (and any other consumer) needs without calling back: the customer and
// the cart's items exactly as the order stores them.
func completedEvent(order domain.ProductOrder, now time.Time) domain.OutboxEvent {
	// The cart was parsed as a JSON object when the order was accepted, so this cannot fail on a
	// stored cart; an order stored without items completes with an empty list.
	var cart struct {
		Items json.RawMessage `json:"items"`
	}
	_ = json.Unmarshal(order.Cart, &cart)
	if len(cart.Items) == 0 || string(cart.Items) == "null" {
		cart.Items = json.RawMessage(`[]`)
	}
	// Marshalling strings and a RawMessage that already parsed cannot fail.
	payload, _ := json.Marshal(struct {
		SagaID     string          `json:"sagaId"`
		OrderID    string          `json:"orderId"`
		CartID     string          `json:"cartId"`
		CustomerID string          `json:"customerId"`
		Items      json.RawMessage `json:"items"`
	}{order.SagaID, order.ID, order.CartID, order.CustomerID, cart.Items})
	return domain.OutboxEvent{
		ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementCompleted, Payload: payload,
		Status: domain.OutboxStatusPending, CreatedAt: now.UTC(),
	}
}

func (u *orderUseCase) RecordFulfilment(ctx context.Context, cmd domain.FulfilmentCommand) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	now := u.now()
	var terminationFailed bool
	result, err := u.repo.RecordFulfilment(ctx, cmd, now, func(o domain.ProductOrder, previous string) domain.OutboxEvent {
		terminationFailed = o.TerminationFailed()
		return fulfilmentChangedEvent(o, previous, now)
	})
	if err != nil {
		return err
	}
	switch {
	case result != domain.FulfilmentApplied:
		// A redelivery or an event older than what is recorded: the recorded state stands.
		slog.InfoContext(ctx, "service order state not recorded", "orderId", cmd.OrderID, "serviceOrderId", cmd.ServiceOrderID, "state", cmd.State, "result", result)
	case terminationFailed:
		// The reason is free text from Service Ordering and logs are not erasable: only its length is
		// logged (the text is in the order's fulfilment_reason, which the erasure clears).
		// The product has ended in Product Inventory and Billing, its service stays configured and its
		// resources are kept: an operator must act (ARCHITECTURE s.1.7). The alert key is stable so a
		// log based alert rule can match it.
		slog.ErrorContext(ctx, "product termination failed: the service is still configured and its resources are kept, operator action needed",
			"alert", AlertTerminationFailed, "orderId", cmd.OrderID, "serviceOrderId", cmd.ServiceOrderID, "reasonLength", len(cmd.Reason))
	case cmd.State == domain.FulfilmentFailed:
		// Recorded only: handling the fallout is gap-025-assurance-sla-and-fallout.
		slog.WarnContext(ctx, "service order failed: product order has fulfilment fallout", "orderId", cmd.OrderID, "serviceOrderId", cmd.ServiceOrderID, "reasonLength", len(cmd.Reason))
	}
	return nil
}

// AlertTerminationFailed is the value of the "alert" attribute of the Error log written when the
// service order of a termination failed.
const AlertTerminationFailed = "product_termination_failed"

// kindOf is the order's kind; an order stored without one is a purchase.
func kindOf(o domain.ProductOrder) string {
	if o.Kind == "" {
		return domain.KindPurchase
	}
	return o.Kind
}

// fulfilmentChangedEvent is evt.order.management.fulfilment.changed, the product order's
// notification that its fulfilment moved: the order and saga, the product order's own state (which
// the fulfilment never changes), the service order and its new state, the state it replaced
// (absent for the first report) and, for a failed service order, fallout: true.
func fulfilmentChangedEvent(order domain.ProductOrder, previous string, now time.Time) domain.OutboxEvent {
	f := order.Fulfilment
	// Marshalling strings, a bool and a time cannot fail.
	payload, _ := json.Marshal(struct {
		SagaID          string    `json:"sagaId"`
		OrderID         string    `json:"orderId"`
		CustomerID      string    `json:"customerId"`
		Kind            string    `json:"kind"`
		State           string    `json:"state"`
		ServiceOrderID  string    `json:"serviceOrderId"`
		FulfilmentState string    `json:"fulfilmentState"`
		PreviousState   string    `json:"previousFulfilmentState,omitempty"`
		Reason          string    `json:"reason,omitempty"`
		Fallout         bool      `json:"fallout"`
		Date            time.Time `json:"date"`
	}{order.SagaID, order.ID, order.CustomerID, kindOf(order), order.State, f.ServiceOrderID, f.State, previous, f.Reason, f.Fallout(), f.At})
	return domain.OutboxEvent{
		ID: uuid.NewString(), Topic: domain.EvtFulfilmentChanged, Payload: payload,
		Status: domain.OutboxStatusPending, CreatedAt: now.UTC(),
	}
}

func (u *orderUseCase) RecordInstallation(ctx context.Context, cmd domain.InstallationCommand) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	if !cmd.ForOrder() {
		// A visit booked by hand for no product order: not ours, nothing to record or retry.
		slog.InfoContext(ctx, "completed work order names no product order, ignored", "workOrderId", cmd.WorkOrderID)
		return nil
	}
	now := u.now()
	result, state, err := u.repo.RecordInstallation(ctx, cmd, now, func(o domain.ProductOrder) domain.OutboxEvent {
		return installationCompletedEvent(o, cmd.AppointmentID, now)
	})
	if err != nil {
		return err
	}
	switch {
	case result != domain.InstallationApplied:
		// A redelivery, or a second work order of an order whose first visit stands.
		slog.InfoContext(ctx, "completed work order not recorded", "orderId", cmd.OrderID, "workOrderId", cmd.WorkOrderID, "result", result)
	case state == domain.StateCancelled:
		// The visit happened although the order was cancelled: recorded, for an operator to reconcile.
		slog.WarnContext(ctx, "installation completed for a cancelled product order", "orderId", cmd.OrderID, "workOrderId", cmd.WorkOrderID)
	}
	return nil
}

// installationCompletedEvent is evt.order.management.installation.completed, the product order's
// notification that its installation visit was completed: the order and saga, the product order's
// own state (which the installation never changes), the work order and its appointment, and the
// completion date.
func installationCompletedEvent(order domain.ProductOrder, appointmentID string, now time.Time) domain.OutboxEvent {
	i := order.Installation
	// Marshalling strings and a time cannot fail.
	payload, _ := json.Marshal(struct {
		SagaID        string    `json:"sagaId"`
		OrderID       string    `json:"orderId"`
		CustomerID    string    `json:"customerId"`
		State         string    `json:"state"`
		WorkOrderID   string    `json:"workOrderId"`
		AppointmentID string    `json:"appointmentId,omitempty"`
		Date          time.Time `json:"date"`
	}{order.SagaID, order.ID, order.CustomerID, order.State, i.WorkOrderID, appointmentID, i.CompletedAt})
	return domain.OutboxEvent{
		ID: uuid.NewString(), Topic: domain.EvtInstallationCompleted, Payload: payload,
		Status: domain.OutboxStatusPending, CreatedAt: now.UTC(),
	}
}

func (u *orderUseCase) GetOrder(ctx context.Context, id string) (domain.ProductOrder, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.ProductOrder{}, domain.ErrNotFound
	}
	return u.repo.GetOrder(ctx, id)
}

func (u *orderUseCase) ListOrders(ctx context.Context, filter domain.OrderFilter, offset, limit int) ([]domain.ProductOrder, error) {
	if !filter.Valid() {
		return nil, fmt.Errorf("%w: unknown kind or fulfilment filter", domain.ErrInvalidRequest)
	}
	return u.repo.ListOrders(ctx, filter, offset, limit)
}

func (u *orderUseCase) TerminateProducts(ctx context.Context, req domain.TerminationRequest) (domain.ProductOrder, error) {
	if u.products == nil {
		return domain.ProductOrder{}, domain.ErrTerminationUnavailable
	}
	if err := req.Validate(); err != nil {
		return domain.ProductOrder{}, err
	}
	products := make([]domain.OwnedProduct, len(req.ProductIDs))
	for i, id := range req.ProductIDs {
		p, err := u.products.Product(ctx, id)
		if err != nil {
			return domain.ProductOrder{}, err
		}
		products[i] = p
	}
	t, err := req.Terminable(products)
	if err != nil {
		return domain.ProductOrder{}, err
	}
	order := domain.NewTerminationOrder(t, u.now())
	if err := u.repo.CreateTermination(ctx, order, products, terminationRequestedEvent); err != nil {
		return domain.ProductOrder{}, err
	}
	return order, nil
}

// terminationRequestedEvent is evt.order.management.termination.requested: the order, its customer,
// the termination date (the order's) and the items (action delete, the product, its offering and the
// order item it was sold with), exactly as the order stores them, so no consumer calls back.
func terminationRequestedEvent(order domain.ProductOrder) domain.OutboxEvent {
	var doc struct {
		Items           json.RawMessage `json:"items"`
		TerminationDate time.Time       `json:"terminationDate"`
	}
	// The document was written by NewTerminationOrder: it parses.
	_ = json.Unmarshal(order.Cart, &doc)
	// Strings, a time and a RawMessage that already parsed cannot fail to marshal.
	payload, _ := json.Marshal(struct {
		SagaID          string          `json:"sagaId"`
		OrderID         string          `json:"orderId"`
		CustomerID      string          `json:"customerId"`
		TerminationDate time.Time       `json:"terminationDate"`
		Items           json.RawMessage `json:"items"`
	}{order.SagaID, order.ID, order.CustomerID, doc.TerminationDate, doc.Items})
	return domain.OutboxEvent{
		ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementTerminationRequested, Payload: payload,
		Status: domain.OutboxStatusPending, CreatedAt: order.CreatedAt,
	}
}
