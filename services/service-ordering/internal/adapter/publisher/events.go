package publisher

import (
	"time"

	"tmf/services/service-ordering/internal/core/domain"
)

// The event body carries opaque ids and the state: no customer data, and no characteristics (a
// consumer that needs the order reads it).

type orderEvent struct {
	ServiceOrder orderPayload `json:"serviceOrder"`
}

type orderPayload struct {
	ID                 string        `json:"id"`
	ExternalID         string        `json:"externalId"`
	OrderID            string        `json:"orderId,omitempty"`
	SagaID             string        `json:"sagaId,omitempty"`
	CustomerID         string        `json:"customerId,omitempty"`
	State              string        `json:"state"`
	PreviousState      string        `json:"previousState,omitempty"`
	Reason             string        `json:"reason,omitempty"`
	CancellationReason string        `json:"cancellationReason,omitempty"`
	OrderDate          time.Time     `json:"orderDate"`
	StartDate          *time.Time    `json:"startDate,omitempty"`
	CompletionDate     *time.Time    `json:"completionDate,omitempty"`
	CancellationDate   *time.Time    `json:"cancellationDate,omitempty"`
	ServiceOrderItem   []itemPayload `json:"serviceOrderItem"`
}

type itemPayload struct {
	ID                 string  `json:"id"`
	Action             string  `json:"action"`
	State              string  `json:"state"`
	ProductOrderItemID string  `json:"productOrderItemId,omitempty"`
	Service            service `json:"service"`
}

type service struct {
	ServiceSpecification specRef `json:"serviceSpecification"`
}

type specRef struct {
	ID           string `json:"id"`
	ReferredType string `json:"@referredType,omitempty"`
}

func toEvent(o domain.Order, previous string) orderEvent {
	p := orderPayload{
		ID: o.ID, ExternalID: o.ExternalID, OrderID: o.OrderID, SagaID: o.SagaID, CustomerID: o.CustomerID,
		State: o.State, PreviousState: previous, Reason: o.Reason, CancellationReason: o.CancellationReason,
		OrderDate: o.CreatedAt, StartDate: o.StartedAt, CompletionDate: o.CompletedAt, CancellationDate: o.CancelledAt,
		ServiceOrderItem: make([]itemPayload, len(o.Items)),
	}
	for i, it := range o.Items {
		p.ServiceOrderItem[i] = itemPayload{
			ID: it.ID, Action: it.Action, State: it.State, ProductOrderItemID: it.ProductOrderItemID,
			Service: service{ServiceSpecification: specRef{ID: it.SpecificationID, ReferredType: it.SpecificationType}},
		}
	}
	return orderEvent{ServiceOrder: p}
}
