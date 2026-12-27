// Package handler adapts RabbitMQ events and the TMF639 REST API to the resource use cases.
package handler

import (
	"context"
	"encoding/json"
	"errors"

	"tmf/pkg/rabbitmq"
	"tmf/services/resource-inventory/internal/core/domain"
	"tmf/services/resource-inventory/internal/core/ports"
)

// EventHandler consumes the events Resource Inventory reacts to.
type EventHandler struct{ uc ports.ResourceUseCase }

// NewEventHandler wires the handler to its use case.
func NewEventHandler(uc ports.ResourceUseCase) *EventHandler { return &EventHandler{uc: uc} }

// HandleResourceOrderCompleted handles evt.resource.order.completed
// (docs/interfaces/resource-allocation.json): the resources the order's items hold become
// reserved inventory resources.
func (h *EventHandler) HandleResourceOrderCompleted(ctx context.Context, payload []byte) error {
	return handle(payload, func(evt domain.ResourceOrderEvent) error { return h.uc.ResourceOrderCompleted(ctx, evt) })
}

// HandleResourceOrderCancelled handles evt.resource.order.cancelled: the resources of the order
// are retired.
func (h *EventHandler) HandleResourceOrderCancelled(ctx context.Context, payload []byte) error {
	return handle(payload, func(evt domain.ResourceOrderEvent) error { return h.uc.ResourceOrderCancelled(ctx, evt) })
}

// HandleServiceActivationCompleted handles evt.service.activation.completed
// (docs/interfaces/service-activation.json): the resources of the activated service order item go
// in service. A body that is not JSON or names no completed activation is dead-lettered.
func (h *EventHandler) HandleServiceActivationCompleted(ctx context.Context, payload []byte) error {
	var evt struct {
		ServiceActivation struct {
			ExternalID string `json:"externalId"`
			State      string `json:"state"`
		} `json:"serviceActivation"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := h.uc.ServiceActivationCompleted(ctx, domain.ServiceActivationEvent{
		ExternalID: evt.ServiceActivation.ExternalID, State: evt.ServiceActivation.State,
	})
	if errors.Is(err, domain.ErrInvalidEvent) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// handle decodes the event and calls the use case. An event that can never be processed (not
// JSON, an order id that is not a UUID, an item without an id or without its resource) is
// dead-lettered (rabbitmq.Permanent) instead of retried; any other failure is returned so the
// message is redelivered (both use cases are idempotent per resource order item).
func handle(payload []byte, call func(domain.ResourceOrderEvent) error) error {
	var evt struct {
		ResourceOrder struct {
			ID         string `json:"id"`
			ExternalID string `json:"externalId"`
			OrderItem  []struct {
				ID       string `json:"id"`
				Action   string `json:"action"`
				Resource struct {
					ID                    string `json:"id"`
					Name                  string `json:"name"`
					ResourceSpecification struct {
						ID string `json:"id"`
					} `json:"resourceSpecification"`
				} `json:"resource"`
			} `json:"orderItem"`
		} `json:"resourceOrder"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	ro := evt.ResourceOrder
	items := make([]domain.OrderItem, len(ro.OrderItem))
	for i, it := range ro.OrderItem {
		items[i] = domain.OrderItem{
			ID: it.ID, Action: it.Action, ResourceID: it.Resource.ID, ResourceName: it.Resource.Name,
			SpecificationID: it.Resource.ResourceSpecification.ID,
		}
	}
	err := call(domain.ResourceOrderEvent{ResourceOrderID: ro.ID, ExternalID: ro.ExternalID, Items: items})
	if errors.Is(err, domain.ErrInvalidEvent) {
		return rabbitmq.Permanent(err)
	}
	return err
}
