package publisher

import (
	"time"

	"tmf/services/assurance/internal/core/domain"
)

// The event body carries opaque ids, the status and the resolution: no customer data. A consumer
// of evt.troubleticket.resolved resumes the process from source, ticketType, the order ids and
// resolutionCode.

type ticketEvent struct {
	TroubleTicket ticketPayload `json:"troubleTicket"`
}

type ticketPayload struct {
	ID                 string     `json:"id"`
	Name               string     `json:"name"`
	Description        string     `json:"description,omitempty"`
	Severity           string     `json:"severity"`
	TicketType         string     `json:"ticketType"`
	Source             string     `json:"source"`
	Status             string     `json:"status"`
	StatusChangeReason string     `json:"statusChangeReason,omitempty"`
	Resolution         string     `json:"resolution,omitempty"`
	ResolutionCode     string     `json:"resolutionCode,omitempty"`
	OrderID            string     `json:"orderId,omitempty"`
	ServiceOrderID     string     `json:"serviceOrderId,omitempty"`
	SagaID             string     `json:"sagaId,omitempty"`
	CustomerID         string     `json:"customerId,omitempty"`
	CreationDate       time.Time  `json:"creationDate"`
	StatusChangeDate   time.Time  `json:"statusChangeDate"`
	ResolutionDate     *time.Time `json:"resolutionDate,omitempty"`
	// ExpectedResolutionDate is the SLA due date (TMF621); SLABreachDate when it was found passed.
	ExpectedResolutionDate *time.Time      `json:"expectedResolutionDate,omitempty"`
	SLABreachDate          *time.Time      `json:"slaBreachDate,omitempty"`
	RelatedEntity          []relatedEntity `json:"relatedEntity,omitempty"`
}

// relatedEntity is the TMF621 RelatedEntity: the order the ticket is about.
type relatedEntity struct {
	ID           string `json:"id"`
	Role         string `json:"role"`
	ReferredType string `json:"@referredType"`
}

func toEvent(t domain.Ticket) ticketEvent {
	p := ticketPayload{
		ID: t.ID, Name: t.Name, Description: t.Description, Severity: t.Severity, TicketType: t.TicketType,
		Source: t.Source, Status: t.Status, StatusChangeReason: t.StatusChangeReason, Resolution: t.Resolution,
		ResolutionCode: t.ResolutionCode, OrderID: t.OrderID, ServiceOrderID: t.ServiceOrderID, SagaID: t.SagaID,
		CustomerID: t.CustomerID, CreationDate: t.CreatedAt, StatusChangeDate: t.UpdatedAt, ResolutionDate: t.ResolvedAt,
		ExpectedResolutionDate: t.ExpectedResolutionDate, SLABreachDate: t.SLABreachedAt,
	}
	if t.OrderID != "" {
		p.RelatedEntity = append(p.RelatedEntity, relatedEntity{ID: t.OrderID, Role: "productOrder", ReferredType: "ProductOrder"})
	}
	if t.ServiceOrderID != "" {
		p.RelatedEntity = append(p.RelatedEntity, relatedEntity{ID: t.ServiceOrderID, Role: "serviceOrder", ReferredType: "ServiceOrder"})
	}
	return ticketEvent{TroubleTicket: p}
}

// orderSLAEvent is evt.order.sla.breached: ids and dates only, no customer data beyond the opaque
// customerId.
type orderSLAEvent struct {
	OrderSLA orderSLAPayload `json:"orderSla"`
}

type orderSLAPayload struct {
	ID         string    `json:"id"`
	OrderID    string    `json:"orderId"`
	SagaID     string    `json:"sagaId,omitempty"`
	CustomerID string    `json:"customerId"`
	Status     string    `json:"status"`
	PlacedDate time.Time `json:"placedDate"`
	// ExpectedFulfilmentDate is the SLA due date; SLABreachDate when it was found passed.
	ExpectedFulfilmentDate time.Time  `json:"expectedFulfilmentDate"`
	SLABreachDate          *time.Time `json:"slaBreachDate,omitempty"`
}

func toOrderSLAEvent(s domain.OrderSLA) orderSLAEvent {
	return orderSLAEvent{OrderSLA: orderSLAPayload{
		ID: s.ID, OrderID: s.OrderID, SagaID: s.SagaID, CustomerID: s.CustomerID, Status: s.Status,
		PlacedDate: s.PlacedAt, ExpectedFulfilmentDate: s.DueAt, SLABreachDate: s.BreachedAt,
	}}
}
