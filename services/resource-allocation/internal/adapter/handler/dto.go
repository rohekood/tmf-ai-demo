package handler

import (
	"time"

	"tmf/services/resource-allocation/internal/core/domain"
)

const rfc3339 = time.RFC3339

type specRefDTO struct {
	ID   string `json:"id"`
	Href string `json:"href,omitempty"`
}

// resourceDTO is the TMF652 ResourceRefOrValue of an order item: the resource specification it
// asks for and, once allocated, the pool resource (id and name: the port name, VLAN id or ONT
// serial).
type resourceDTO struct {
	ID                    string     `json:"id,omitempty"`
	Name                  string     `json:"name,omitempty"`
	ResourceSpecification specRefDTO `json:"resourceSpecification"`
}

type orderItemDTO struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	State  string `json:"state,omitempty"`
	Reason string `json:"reason,omitempty"`
	// CancellationReason and CancellationDate are extensions: when and why the item gave its
	// resource back (the delete action, or the cancellation of the order).
	CancellationReason string      `json:"cancellationReason,omitempty"`
	CancellationDate   *string     `json:"cancellationDate,omitempty"`
	Resource           resourceDTO `json:"resource"`
}

// resourceOrderDTO is a TMF652 ResourceOrder, in the request (externalId and orderItem are read,
// the rest is ignored) and in the response. reason (why an order failed) is an extension.
type resourceOrderDTO struct {
	ID                 string         `json:"id,omitempty"`
	Href               string         `json:"href,omitempty"`
	ExternalID         string         `json:"externalId"`
	State              string         `json:"state,omitempty"`
	Reason             string         `json:"reason,omitempty"`
	CancellationReason string         `json:"cancellationReason,omitempty"`
	OrderDate          string         `json:"orderDate,omitempty"`
	CompletionDate     *string        `json:"completionDate,omitempty"`
	CancellationDate   *string        `json:"cancellationDate,omitempty"`
	OrderItem          []orderItemDTO `json:"orderItem"`
	AtType             string         `json:"@type,omitempty"`
}

func (d resourceOrderDTO) toRequest() domain.OrderRequest {
	r := domain.OrderRequest{ExternalID: d.ExternalID}
	for _, it := range d.OrderItem {
		r.Items = append(r.Items, domain.ItemRequest{ID: it.ID, Action: it.Action, SpecificationID: it.Resource.ResourceSpecification.ID})
	}
	return r
}

func fromOrder(o domain.Order) resourceOrderDTO {
	d := resourceOrderDTO{
		ID: o.ID, Href: OrderPath + "/" + o.ID, ExternalID: o.ExternalID, State: o.State, Reason: o.Reason,
		CancellationReason: o.CancellationReason, OrderDate: o.CreatedAt.Format(rfc3339),
		CompletionDate: formatted(o.CompletedAt), CancellationDate: formatted(o.CancelledAt),
		OrderItem: make([]orderItemDTO, len(o.Items)), AtType: "ResourceOrder",
	}
	for i, it := range o.Items {
		res := resourceDTO{ResourceSpecification: specRefDTO{ID: it.SpecificationID, Href: SpecificationPath + "/" + it.SpecificationID}}
		if it.Resource != nil {
			res.ID, res.Name = it.Resource.ID, it.Resource.Value
		}
		d.OrderItem[i] = orderItemDTO{
			ID: it.ID, Action: it.Action, State: it.State, Reason: it.Reason, Resource: res,
			CancellationReason: it.CancellationReason, CancellationDate: formatted(it.CancelledAt),
		}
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

// cancelDTO is the TMF652 CancelResourceOrder task, in the request and, in the response, with the
// effective cancellation. The order is named by resourceOrder.id, or by the externalId extension.
// orderItem is an extension: the items to give back (the delete action), none meaning the whole
// order; the response lists those items with their state.
type cancelDTO struct {
	ID                        string          `json:"id,omitempty"`
	Href                      string          `json:"href,omitempty"`
	State                     string          `json:"state,omitempty"`
	CancellationReason        string          `json:"cancellationReason,omitempty"`
	EffectiveCancellationDate *string         `json:"effectiveCancellationDate,omitempty"`
	ResourceOrder             orderRefDTO     `json:"resourceOrder"`
	OrderItem                 []cancelItemDTO `json:"orderItem,omitempty"`
	AtType                    string          `json:"@type,omitempty"`
}

// cancelItemDTO names an order item to give back, and in the response says what became of it.
type cancelItemDTO struct {
	ID                 string  `json:"id"`
	Action             string  `json:"action,omitempty"`
	State              string  `json:"state,omitempty"`
	CancellationReason string  `json:"cancellationReason,omitempty"`
	CancellationDate   *string `json:"cancellationDate,omitempty"`
}

type orderRefDTO struct {
	ID         string `json:"id,omitempty"`
	Href       string `json:"href,omitempty"`
	ExternalID string `json:"externalId,omitempty"`
}

func (d cancelDTO) toRequest() domain.CancelRequest {
	r := domain.CancelRequest{
		Order:  domain.OrderRef{ID: d.ResourceOrder.ID, ExternalID: d.ResourceOrder.ExternalID},
		Reason: d.CancellationReason,
	}
	for _, it := range d.OrderItem {
		r.Items = append(r.Items, domain.ItemRelease{ID: it.ID, Action: it.Action})
	}
	return r
}

// fromCancel answers the cancellation of order o (as it is after it) that named the items.
func fromCancel(o domain.Order, items []domain.ItemRelease) cancelDTO {
	d := cancelDTO{
		ID: o.ID, Href: CancelPath + "/" + o.ID, State: o.State, CancellationReason: o.CancellationReason,
		EffectiveCancellationDate: formatted(o.CancelledAt),
		ResourceOrder:             orderRefDTO{ID: o.ID, Href: OrderPath + "/" + o.ID, ExternalID: o.ExternalID},
		AtType:                    "CancelResourceOrder",
	}
	for _, named := range items {
		for _, it := range o.Items {
			if it.ID == named.ID {
				d.OrderItem = append(d.OrderItem, cancelItemDTO{
					ID: it.ID, Action: domain.ActionDelete, State: it.State,
					CancellationReason: it.CancellationReason, CancellationDate: formatted(it.CancelledAt),
				})
			}
		}
	}
	return d
}

// specificationDTO is a TMF634 ResourceSpecification. Ports and ONTs are physical, a VLAN id is
// logical.
type specificationDTO struct {
	ID              string `json:"id"`
	Href            string `json:"href"`
	Name            string `json:"name"`
	Description     string `json:"description"`
	LifecycleStatus string `json:"lifecycleStatus"`
	Category        string `json:"category"`
	AtType          string `json:"@type"`
}

func fromSpecification(s domain.Specification) specificationDTO {
	typ := "PhysicalResourceSpecification"
	if s.Type == domain.TypeVLAN {
		typ = "LogicalResourceSpecification"
	}
	return specificationDTO{
		ID: s.ID, Href: SpecificationPath + "/" + s.ID, Name: s.Name, Description: s.Description,
		LifecycleStatus: "Active", Category: s.Type, AtType: typ,
	}
}

// capacityDTO counts the resources in service (retired ones are in neither total nor allocated).
// low is the capacity alert: the free resources are at most domain.LowCapacityPercent of the total.
type capacityDTO struct {
	Total     int  `json:"total"`
	Allocated int  `json:"allocated"`
	Available int  `json:"available"`
	Retired   int  `json:"retired"`
	Low       bool `json:"low"`
}

// poolDTO is the pool of one resource specification with its capacity.
type poolDTO struct {
	ID                    string      `json:"id"`
	Href                  string      `json:"href"`
	Name                  string      `json:"name"`
	ResourceSpecification specRefDTO  `json:"resourceSpecification"`
	Capacity              capacityDTO `json:"capacity"`
	AtType                string      `json:"@type"`
}

func fromPool(p domain.Pool) poolDTO {
	return poolDTO{
		ID: p.SpecificationID, Href: PoolPath + "/" + p.SpecificationID, Name: p.Name,
		ResourceSpecification: specRefDTO{ID: p.SpecificationID, Href: SpecificationPath + "/" + p.SpecificationID},
		Capacity:              capacityDTO{Total: p.Total, Allocated: p.Allocated, Available: p.Available(), Retired: p.Retired, Low: p.Low()},
		AtType:                "ResourcePool",
	}
}

// poolResourceDTO is one resource of a pool, as the administration adds, lists and retires it.
// name is the port name, VLAN id or ONT serial; allocated says whether an order item holds it now.
type poolResourceDTO struct {
	ID                    string     `json:"id,omitempty"`
	Href                  string     `json:"href,omitempty"`
	Name                  string     `json:"name"`
	ResourceSpecification specRefDTO `json:"resourceSpecification"`
	Allocated             bool       `json:"allocated"`
	Retired               bool       `json:"retired"`
	RetirementDate        *string    `json:"retirementDate,omitempty"`
	AtType                string     `json:"@type,omitempty"`
}

func fromPoolResource(r domain.PoolResource) poolResourceDTO {
	return poolResourceDTO{
		ID: r.ID, Href: PoolPath + "/" + r.SpecificationID + "/resource/" + r.ID, Name: r.Value,
		ResourceSpecification: specRefDTO{ID: r.SpecificationID, Href: SpecificationPath + "/" + r.SpecificationID},
		Allocated:             r.Allocated, Retired: r.Retired(), RetirementDate: formatted(r.RetiredAt), AtType: "PoolResource",
	}
}
