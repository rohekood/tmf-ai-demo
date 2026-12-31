// Package handler adapts RabbitMQ events and the TMF638 REST API to the service use cases.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-inventory/internal/core/domain"
	"tmf/services/service-inventory/internal/core/ports"
)

// EventHandler consumes the events Service Inventory reacts to.
type EventHandler struct{ uc ports.ServiceUseCase }

// NewEventHandler wires the handler to its use case.
func NewEventHandler(uc ports.ServiceUseCase) *EventHandler { return &EventHandler{uc: uc} }

// HandleServiceOrderStateChanged handles evt.service.order.state.changed
// (docs/interfaces/service-ordering.json): the service order with its customer, state and items.
// An event that can never be processed (not JSON, a completed order whose id is not a UUID or one
// of whose items has no id) is dead-lettered (rabbitmq.Permanent) instead of retried; any other
// failure is returned so the message is redelivered (the creation is idempotent per service order
// item).
func (h *EventHandler) HandleServiceOrderStateChanged(ctx context.Context, payload []byte) error {
	var evt struct {
		ServiceOrder struct {
			ID               string `json:"id"`
			OrderID          string `json:"orderId"`
			SagaID           string `json:"sagaId"`
			CustomerID       string `json:"customerId"`
			State            string `json:"state"`
			ServiceOrderItem []struct {
				ID         string `json:"id"`
				Action     string `json:"action"`
				Terminates *struct {
					OrderID string `json:"orderId"`
					ItemID  string `json:"itemId"`
				} `json:"terminates"`
				Service struct {
					ServiceSpecification struct {
						ID string `json:"id"`
					} `json:"serviceSpecification"`
				} `json:"service"`
			} `json:"serviceOrderItem"`
		} `json:"serviceOrder"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	so := evt.ServiceOrder
	items := make([]domain.ServiceOrderItem, len(so.ServiceOrderItem))
	for i, it := range so.ServiceOrderItem {
		items[i] = domain.ServiceOrderItem{ID: it.ID, Action: it.Action, SpecificationID: it.Service.ServiceSpecification.ID}
		if it.Terminates != nil {
			items[i].Terminates = &domain.Target{ProductOrderID: it.Terminates.OrderID, ServiceOrderItemID: it.Terminates.ItemID}
		}
	}
	domainEvt := domain.ServiceOrderEvent{
		ServiceOrderID: so.ID, ProductOrderID: so.OrderID, SagaID: so.SagaID, CustomerID: so.CustomerID,
		State: so.State, Items: items,
	}
	err := h.uc.ServiceOrderStateChanged(ctx, domainEvt)
	if errors.Is(err, domain.ErrInvalidEvent) {
		return rabbitmq.Permanent(err)
	}
	if err == nil && domainEvt.Completed() && so.CustomerID == "" {
		// Warned only once the event has been accepted. Still accepted (a service order created over
		// REST may carry no customer): the services stay reachable by id, but have no owner, so no
		// customer can list them.
		slog.WarnContext(ctx, "service order completed without a customerId: services created without an owner",
			"serviceOrderId", so.ID, "sagaId", so.SagaID)
	}
	return err
}

// HandleProductOrderCancelled handles evt.order.management.cancelled
// (docs/interfaces/order-management.json): a cancelled product order (result cancelled or
// already_cancelled) terminates the services created for it; not_found is ignored. An event that
// is not JSON, or says cancelled without naming the order, is dead-lettered (rabbitmq.Permanent);
// any other failure is returned so the message is redelivered (the termination is idempotent).
func (h *EventHandler) HandleProductOrderCancelled(ctx context.Context, payload []byte) error {
	var evt struct {
		OrderID string `json:"orderId"`
		Result  string `json:"result"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := h.uc.ProductOrderCancelled(ctx, domain.ProductOrderCancelledEvent{OrderID: evt.OrderID, Result: evt.Result})
	if errors.Is(err, domain.ErrInvalidEvent) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// HandleCustomerDeleted handles evt.customer.deleted (docs/interfaces/customer-erasure.json): it
// erases the customer (docs/architecture/PERSONAL_DATA.md section 4). A body that is not
// {"id": <string of 1-255 characters>} is dead-lettered without retries (rabbitmq.Permanent); any
// failure of the erase or of the confirmation is retried, and only a committed erase is
// acknowledged.
func (h *EventHandler) HandleCustomerDeleted(ctx context.Context, payload []byte) error {
	return erasure.Handler(func(ctx context.Context, customerID string) error {
		return h.uc.EraseCustomer(ctx, customerID)
	})(ctx, payload)
}
