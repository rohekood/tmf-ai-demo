package publisher

import (
	"strconv"
	"time"

	"tmf/services/service-ordering/internal/core/domain"
)

// The event body carries opaque ids and the state: no customer data, and no characteristics (a
// consumer that needs the order reads it).

type orderEvent struct {
	ServiceOrder orderPayload `json:"serviceOrder"`
}

type orderPayload struct {
	ID                 string     `json:"id"`
	ExternalID         string     `json:"externalId"`
	OrderID            string     `json:"orderId,omitempty"`
	SagaID             string     `json:"sagaId,omitempty"`
	CustomerID         string     `json:"customerId,omitempty"`
	State              string     `json:"state"`
	PreviousState      string     `json:"previousState,omitempty"`
	Reason             string     `json:"reason,omitempty"`
	CancellationReason string     `json:"cancellationReason,omitempty"`
	OrderDate          time.Time  `json:"orderDate"`
	StartDate          *time.Time `json:"startDate,omitempty"`
	CompletionDate     *time.Time `json:"completionDate,omitempty"`
	CancellationDate   *time.Time `json:"cancellationDate,omitempty"`
	// NothingToFulfil is set on the acknowledged event of an order no item of which needs a pool
	// resource, so nothing will take it (Order Management lets its product be terminated).
	NothingToFulfil  bool          `json:"nothingToFulfil,omitempty"`
	ServiceOrderItem []itemPayload `json:"serviceOrderItem"`
}

type itemPayload struct {
	ID                 string  `json:"id"`
	Action             string  `json:"action"`
	State              string  `json:"state"`
	ProductOrderItemID string  `json:"productOrderItemId,omitempty"`
	Service            service `json:"service"`
	// Terminates is set on a delete item: the service item it takes down.
	Terminates *targetPayload `json:"terminates,omitempty"`
}

type targetPayload struct {
	OrderID string `json:"orderId"`
	ItemID  string `json:"itemId"`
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
		NothingToFulfil: o.NothingToFulfil, ServiceOrderItem: make([]itemPayload, len(o.Items)),
	}
	for i, it := range o.Items {
		p.ServiceOrderItem[i] = itemPayload{
			ID: it.ID, Action: it.Action, State: it.State, ProductOrderItemID: it.ProductOrderItemID,
			Service: service{ServiceSpecification: specRef{ID: it.SpecificationID, ReferredType: it.SpecificationType}},
		}
		if it.Terminates != nil {
			p.ServiceOrderItem[i].Terminates = &targetPayload{OrderID: it.Terminates.OrderID, ItemID: it.Terminates.ItemID}
		}
	}
	return orderEvent{ServiceOrder: p}
}

// resourceCreate is cmd.resource.order.create: the TMF652 ResourceOrder (docs/interfaces/resource-allocation.json).
type resourceCreate struct {
	ExternalID string         `json:"externalId"`
	OrderItem  []resourceItem `json:"orderItem"`
}

type resourceItem struct {
	ID       string       `json:"id"`
	Action   string       `json:"action"`
	Resource resourceSpec `json:"resource"`
}

type resourceSpec struct {
	ResourceSpecification specRef `json:"resourceSpecification"`
}

// resourceCancel is cmd.resource.order.cancel: the TMF652 CancelResourceOrder naming the order by
// the external id extension.
type resourceCancel struct {
	ResourceOrder      resourceOrderRef `json:"resourceOrder"`
	CancellationReason string           `json:"cancellationReason,omitempty"`
}

type resourceOrderRef struct {
	ExternalID string `json:"externalId"`
}

func toResourceCreate(r domain.ResourceRequest) resourceCreate {
	c := resourceCreate{ExternalID: r.ExternalID, OrderItem: make([]resourceItem, len(r.Specifications))}
	for i, spec := range r.Specifications {
		c.OrderItem[i] = resourceItem{
			ID: strconv.Itoa(i + 1), Action: domain.ActionAdd,
			Resource: resourceSpec{ResourceSpecification: specRef{ID: spec}},
		}
	}
	return c
}

// maxCancellationReasonLen is the longest cancellationReason Resource Allocation accepts.
const maxCancellationReasonLen = 256

func toResourceCancel(r domain.ResourceRequest, reason string) resourceCancel {
	if rs := []rune(reason); len(rs) > maxCancellationReasonLen {
		reason = string(rs[:maxCancellationReasonLen])
	}
	return resourceCancel{ResourceOrder: resourceOrderRef{ExternalID: r.ExternalID}, CancellationReason: reason}
}

// activationCreate is cmd.service.activation.create (docs/interfaces/service-activation.json).
type activationCreate struct {
	ExternalID            string           `json:"externalId"`
	ServiceOrderID        string           `json:"serviceOrderId"`
	ItemID                string           `json:"itemId"`
	SagaID                string           `json:"sagaId,omitempty"`
	ServiceSpecification  specRef          `json:"serviceSpecification"`
	ServiceCharacteristic []characteristic `json:"serviceCharacteristic"`
}

type characteristic struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func toActivationCreate(a domain.Activation) activationCreate {
	cs := a.ActivationCharacteristics()
	c := activationCreate{
		ExternalID: a.ExternalID, ServiceOrderID: a.ServiceOrderID, ItemID: a.ItemID, SagaID: a.SagaID,
		ServiceSpecification:  specRef{ID: a.SpecificationID, ReferredType: a.SpecificationType},
		ServiceCharacteristic: make([]characteristic, len(cs)),
	}
	for i, ch := range cs {
		c.ServiceCharacteristic[i] = characteristic{Name: ch.Name, Value: ch.Value}
	}
	return c
}

// deactivationCreate is cmd.service.deactivation.create (docs/interfaces/service-activation.json):
// take down what the activation activationExternalId configured.
type deactivationCreate struct {
	ExternalID           string  `json:"externalId"`
	ServiceOrderID       string  `json:"serviceOrderId"`
	ItemID               string  `json:"itemId"`
	SagaID               string  `json:"sagaId,omitempty"`
	ActivationExternalID string  `json:"activationExternalId"`
	ServiceSpecification specRef `json:"serviceSpecification"`
}

func toDeactivationCreate(a domain.Activation) deactivationCreate {
	return deactivationCreate{
		ExternalID: a.ExternalID, ServiceOrderID: a.ServiceOrderID, ItemID: a.ItemID, SagaID: a.SagaID,
		ActivationExternalID: a.TargetExternalID,
		ServiceSpecification: specRef{ID: a.SpecificationID, ReferredType: a.SpecificationType},
	}
}

// jeopardyAlertEvent is evt.service.order.jeopardy.alert.created: the TMF641 ServiceOrderJeopardyAlert
// (id, alertDate, exception, jeopardyType, message, name, serviceOrder: ServiceOrderRef) of a
// compensating deactivation that failed or was abandoned, leaving a configuration on the network.
type jeopardyAlertEvent struct {
	Alert jeopardyAlert `json:"serviceOrderJeopardyAlert"`
}

type orderRef struct {
	ID           string `json:"id"`
	ReferredType string `json:"@referredType"`
}

type jeopardyAlert struct {
	ID           string `json:"id"`
	JeopardyType string `json:"jeopardyType"`
	Exception    string `json:"exception"`
	Message      string `json:"message"`
	Name         string `json:"name"`
	// ServiceOrder is the TMF641 ServiceOrderRef of the order the configuration belongs to. The
	// rest are documented extensions: ServiceOrderItemID the item, ActivationExternalID the
	// activation whose configuration stays on the network, State and Attempts the compensation's.
	ServiceOrder         orderRef  `json:"serviceOrder"`
	ServiceOrderItemID   string    `json:"serviceOrderItemId"`
	ActivationExternalID string    `json:"activationExternalId"`
	State                string    `json:"state"`
	Attempts             int       `json:"attempts"`
	AlertDate            time.Time `json:"alertDate"`
}

func toJeopardyAlert(c domain.Compensation) jeopardyAlertEvent {
	exception := "deactivationFailed"
	if c.State == domain.CompensationAbandoned {
		exception = "deactivationUnanswered"
	}
	return jeopardyAlertEvent{Alert: jeopardyAlert{
		ID: c.ExternalID, JeopardyType: "compensationFailed", Exception: exception, Message: c.Reason,
		Name:         "Configuration of a late service activation stays on the network",
		ServiceOrder: orderRef{ID: c.ServiceOrderID, ReferredType: "ServiceOrder"}, ServiceOrderItemID: c.ItemID, ActivationExternalID: c.ActivationExternalID,
		State: c.State, Attempts: c.Attempts, AlertDate: c.UpdatedAt,
	}}
}
