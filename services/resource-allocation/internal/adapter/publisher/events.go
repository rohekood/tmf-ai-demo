package publisher

import (
	"time"

	"tmf/services/resource-allocation/internal/core/domain"
)

// The event bodies carry opaque ids, the specification and the allocated resource's name (a port
// name, a VLAN id, an ONT serial): no customer data.

type orderEvent struct {
	ResourceOrder orderPayload `json:"resourceOrder"`
}

type orderPayload struct {
	ID                 string        `json:"id"`
	ExternalID         string        `json:"externalId"`
	State              string        `json:"state"`
	Reason             string        `json:"reason,omitempty"`
	CancellationReason string        `json:"cancellationReason,omitempty"`
	OrderItem          []itemPayload `json:"orderItem"`
	CompletionDate     *time.Time    `json:"completionDate,omitempty"`
	CancellationDate   *time.Time    `json:"cancellationDate,omitempty"`
}

type itemPayload struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// CancellationReason and CancellationDate are set on an item that gave its resource back.
	CancellationReason string          `json:"cancellationReason,omitempty"`
	CancellationDate   *time.Time      `json:"cancellationDate,omitempty"`
	Resource           resourcePayload `json:"resource"`
}

type resourcePayload struct {
	ID                    string  `json:"id,omitempty"`
	Value                 string  `json:"name,omitempty"`
	ResourceSpecification specRef `json:"resourceSpecification"`
}

type specRef struct {
	ID string `json:"id"`
}

func toEvent(o domain.Order) orderEvent {
	p := orderPayload{
		ID: o.ID, ExternalID: o.ExternalID, State: o.State, Reason: o.Reason, CancellationReason: o.CancellationReason,
		OrderItem: make([]itemPayload, len(o.Items)), CompletionDate: o.CompletedAt, CancellationDate: o.CancelledAt,
	}
	for i, it := range o.Items {
		res := resourcePayload{ResourceSpecification: specRef{ID: it.SpecificationID}}
		if it.Resource != nil {
			res.ID, res.Value = it.Resource.ID, it.Resource.Value
		}
		p.OrderItem[i] = itemPayload{
			ID: it.ID, Action: it.Action, State: it.State, Reason: it.Reason, Resource: res,
			CancellationReason: it.CancellationReason, CancellationDate: it.CancelledAt,
		}
	}
	return orderEvent{ResourceOrder: p}
}
