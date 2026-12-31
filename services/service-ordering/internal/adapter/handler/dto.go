package handler

import (
	"time"

	"tmf/services/service-ordering/internal/core/domain"
)

const rfc3339 = time.RFC3339

type specRefDTO struct {
	ID           string `json:"id"`
	ReferredType string `json:"@referredType,omitempty"`
}

type characteristicDTO struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// serviceDTO is the TMF641 ServiceRefOrValue of an item: the specification the service is ordered
// from and the characteristics the order sets.
type serviceDTO struct {
	ServiceSpecification  specRefDTO          `json:"serviceSpecification"`
	ServiceCharacteristic []characteristicDTO `json:"serviceCharacteristic,omitempty"`
}

type orderItemRefDTO struct {
	ID string `json:"id"`
}

type relationshipDTO struct {
	RelationshipType string          `json:"relationshipType"`
	OrderItem        orderItemRefDTO `json:"orderItem"`
}

// orderItemDTO is a TMF641 ServiceOrderItem. productOrderItemId and offeringId are extensions: the
// product order item the service item came from.
type orderItemDTO struct {
	ID                    string            `json:"id"`
	Action                string            `json:"action,omitempty"`
	State                 string            `json:"state,omitempty"`
	ProductOrderItemID    string            `json:"productOrderItemId,omitempty"`
	OfferingID            string            `json:"offeringId,omitempty"`
	Service               serviceDTO        `json:"service"`
	OrderItemRelationship []relationshipDTO `json:"orderItemRelationship,omitempty"`
	// Terminates is an extension on a delete item: the item of the service order of a product
	// order (orderId) that it takes down.
	Terminates *targetDTO `json:"terminates,omitempty"`
}

type targetDTO struct {
	OrderID string `json:"orderId"`
	ItemID  string `json:"itemId"`
}

// serviceOrderDTO is a TMF641 ServiceOrder, in the request (externalId, the extensions orderId,
// sagaId and customerId, and serviceOrderItem are read, the rest is ignored) and in the response.
// This is also the body of cmd.service.order.create. reason (why an order failed) is an extension.
type serviceOrderDTO struct {
	ID                 string         `json:"id,omitempty"`
	Href               string         `json:"href,omitempty"`
	ExternalID         string         `json:"externalId"`
	OrderID            string         `json:"orderId,omitempty"`
	SagaID             string         `json:"sagaId,omitempty"`
	CustomerID         string         `json:"customerId,omitempty"`
	State              string         `json:"state,omitempty"`
	Reason             string         `json:"reason,omitempty"`
	CancellationReason string         `json:"cancellationReason,omitempty"`
	OrderDate          string         `json:"orderDate,omitempty"`
	StartDate          *string        `json:"startDate,omitempty"`
	CompletionDate     *string        `json:"completionDate,omitempty"`
	CancellationDate   *string        `json:"cancellationDate,omitempty"`
	ServiceOrderItem   []orderItemDTO `json:"serviceOrderItem"`
	AtType             string         `json:"@type,omitempty"`
}

func (d serviceOrderDTO) toRequest() domain.OrderRequest {
	r := domain.OrderRequest{ExternalID: d.ExternalID, OrderID: d.OrderID, SagaID: d.SagaID, CustomerID: d.CustomerID}
	for _, it := range d.ServiceOrderItem {
		ir := domain.ItemRequest{
			ID: it.ID, Action: it.Action, ProductOrderItemID: it.ProductOrderItemID, OfferingID: it.OfferingID,
			SpecificationID: it.Service.ServiceSpecification.ID, SpecificationType: it.Service.ServiceSpecification.ReferredType,
		}
		if it.Terminates != nil {
			ir.Terminates = &domain.Target{OrderID: it.Terminates.OrderID, ItemID: it.Terminates.ItemID}
		}
		for _, c := range it.Service.ServiceCharacteristic {
			ir.Characteristics = append(ir.Characteristics, domain.Characteristic(c))
		}
		for _, rel := range it.OrderItemRelationship {
			ir.Relationships = append(ir.Relationships, domain.Relationship{Type: rel.RelationshipType, ItemID: rel.OrderItem.ID})
		}
		r.Items = append(r.Items, ir)
	}
	return r
}

func fromOrder(o domain.Order) serviceOrderDTO {
	d := serviceOrderDTO{
		ID: o.ID, Href: OrderPath + "/" + o.ID, ExternalID: o.ExternalID, OrderID: o.OrderID, SagaID: o.SagaID,
		CustomerID: o.CustomerID, State: o.State, Reason: o.Reason, CancellationReason: o.CancellationReason,
		OrderDate: o.CreatedAt.Format(rfc3339), StartDate: formatted(o.StartedAt), CompletionDate: formatted(o.CompletedAt),
		CancellationDate: formatted(o.CancelledAt), ServiceOrderItem: make([]orderItemDTO, len(o.Items)),
		AtType: "ServiceOrder",
	}
	for i, it := range o.Items {
		item := orderItemDTO{
			ID: it.ID, Action: it.Action, State: it.State, ProductOrderItemID: it.ProductOrderItemID, OfferingID: it.OfferingID,
			Service: serviceDTO{ServiceSpecification: specRefDTO{ID: it.SpecificationID, ReferredType: it.SpecificationType}},
		}
		if it.Terminates != nil {
			item.Terminates = &targetDTO{OrderID: it.Terminates.OrderID, ItemID: it.Terminates.ItemID}
		}
		for _, c := range it.Characteristics {
			item.Service.ServiceCharacteristic = append(item.Service.ServiceCharacteristic, characteristicDTO(c))
		}
		for _, rel := range it.Relationships {
			item.OrderItemRelationship = append(item.OrderItemRelationship,
				relationshipDTO{RelationshipType: rel.Type, OrderItem: orderItemRefDTO{ID: rel.ItemID}})
		}
		d.ServiceOrderItem[i] = item
	}
	return d
}

func formatted(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format(rfc3339)
	return &s
}

// patchDTO is the body of PATCH serviceOrder: the state to move to, with the reason of a failure
// (reason) or of a cancellation (cancellationReason). The TMF630 meta fields (@type, @baseType,
// @schemaLocation, href, id) are accepted so a standard client body is not refused, but they carry
// nothing to act on: they are ignored, except that an id must be the path id. Any other field is
// rejected by the strict decode.
type patchDTO struct {
	Type               string  `json:"@type,omitempty"`
	BaseType           string  `json:"@baseType,omitempty"`
	SchemaLocation     string  `json:"@schemaLocation,omitempty"`
	Href               string  `json:"href,omitempty"`
	ID                 *string `json:"id,omitempty"`
	State              string  `json:"state"`
	Reason             string  `json:"reason,omitempty"`
	CancellationReason string  `json:"cancellationReason,omitempty"`
}

func (d patchDTO) toRequest(id string) domain.TransitionRequest {
	reason := d.Reason
	if d.State == domain.StateCancelled && d.CancellationReason != "" {
		reason = d.CancellationReason
	}
	return domain.TransitionRequest{Order: domain.OrderRef{ID: id}, To: d.State, Reason: reason}
}

// cancelDTO is the TMF641 CancelServiceOrder task, in the request and, in the response, with the
// effective cancellation. The order is named by serviceOrder.id, or by the externalId extension.
type cancelDTO struct {
	ID                        string      `json:"id,omitempty"`
	State                     string      `json:"state,omitempty"`
	CancellationReason        string      `json:"cancellationReason,omitempty"`
	EffectiveCancellationDate *string     `json:"effectiveCancellationDate,omitempty"`
	ServiceOrder              orderRefDTO `json:"serviceOrder"`
	AtType                    string      `json:"@type,omitempty"`
}

type orderRefDTO struct {
	ID         string `json:"id,omitempty"`
	Href       string `json:"href,omitempty"`
	ExternalID string `json:"externalId,omitempty"`
}

func (d cancelDTO) toRequest() domain.TransitionRequest {
	return domain.TransitionRequest{
		Order:  domain.OrderRef{ID: d.ServiceOrder.ID, ExternalID: d.ServiceOrder.ExternalID},
		To:     domain.StateCancelled,
		Reason: d.CancellationReason,
	}
}

// taskDone is the TMF641 task state of a cancellation: it is applied in the request that carries
// it, so by the time the response is written the task is done. The order's own state (cancelled)
// is on serviceOrder, whose href resolves. The task is not stored, so it has no href of its own.
const taskDone = "done"

func fromCancel(o domain.Order) cancelDTO {
	return cancelDTO{
		ID: o.ID, State: taskDone, CancellationReason: o.CancellationReason,
		EffectiveCancellationDate: formatted(o.CancelledAt),
		ServiceOrder:              orderRefDTO{ID: o.ID, Href: OrderPath + "/" + o.ID, ExternalID: o.ExternalID},
		AtType:                    "CancelServiceOrder",
	}
}

// createdRefDTO is what a caller without the read scope gets back from an idempotent repeat of a
// create: the order's identity and state, nothing of its content.
type createdRefDTO struct {
	ID         string `json:"id"`
	Href       string `json:"href"`
	State      string `json:"state"`
	ExternalID string `json:"externalId"`
}
