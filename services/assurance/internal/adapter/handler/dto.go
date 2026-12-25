package handler

import (
	"time"

	"tmf/services/assurance/internal/core/domain"
)

const rfc3339 = time.RFC3339

type relatedEntityDTO struct {
	ID           string `json:"id"`
	Role         string `json:"role"`
	ReferredType string `json:"@referredType"`
}

// troubleTicketDTO is a TMF621 TroubleTicket, in the request of POST (name, description, severity,
// ticketType and the extensions orderId, serviceOrderId, sagaId and customerId are read, the rest is
// ignored) and in the response. source, resolution and resolutionCode are extensions.
type troubleTicketDTO struct {
	ID                 string  `json:"id,omitempty"`
	Href               string  `json:"href,omitempty"`
	Name               string  `json:"name"`
	Description        string  `json:"description,omitempty"`
	Severity           string  `json:"severity,omitempty"`
	TicketType         string  `json:"ticketType,omitempty"`
	Status             string  `json:"status,omitempty"`
	StatusChangeReason string  `json:"statusChangeReason,omitempty"`
	StatusChangeDate   string  `json:"statusChangeDate,omitempty"`
	CreationDate       string  `json:"creationDate,omitempty"`
	ResolutionDate     *string `json:"resolutionDate,omitempty"`
	// ExpectedResolutionDate is the SLA due date (TMF621); slaBreachDate (extension) is set once
	// the monitor found the ticket open after it.
	ExpectedResolutionDate *string            `json:"expectedResolutionDate,omitempty"`
	SLABreachDate          *string            `json:"slaBreachDate,omitempty"`
	Resolution             string             `json:"resolution,omitempty"`
	ResolutionCode         string             `json:"resolutionCode,omitempty"`
	Source                 string             `json:"source,omitempty"`
	OrderID                string             `json:"orderId,omitempty"`
	ServiceOrderID         string             `json:"serviceOrderId,omitempty"`
	SagaID                 string             `json:"sagaId,omitempty"`
	CustomerID             string             `json:"customerId,omitempty"`
	RelatedEntity          []relatedEntityDTO `json:"relatedEntity,omitempty"`
	AtType                 string             `json:"@type,omitempty"`
}

// toRequest is the manual ticket of a POST: the severity defaults to minor and the type to general.
func (d troubleTicketDTO) toRequest() domain.TicketRequest {
	r := domain.TicketRequest{
		Name: d.Name, Description: d.Description, Severity: d.Severity, TicketType: d.TicketType,
		Source: domain.SourceManual, OrderID: d.OrderID, ServiceOrderID: d.ServiceOrderID, SagaID: d.SagaID, CustomerID: d.CustomerID,
	}
	if r.Severity == "" {
		r.Severity = domain.SeverityMinor
	}
	if r.TicketType == "" {
		r.TicketType = domain.TypeGeneral
	}
	return r
}

func fromTicket(t domain.Ticket) troubleTicketDTO {
	d := troubleTicketDTO{
		ID: t.ID, Href: TicketPath + "/" + t.ID, Name: t.Name, Description: t.Description, Severity: t.Severity,
		TicketType: t.TicketType, Status: t.Status, StatusChangeReason: t.StatusChangeReason,
		StatusChangeDate: t.UpdatedAt.Format(rfc3339), CreationDate: t.CreatedAt.Format(rfc3339),
		Resolution: t.Resolution, ResolutionCode: t.ResolutionCode, Source: t.Source, OrderID: t.OrderID,
		ServiceOrderID: t.ServiceOrderID, SagaID: t.SagaID, CustomerID: t.CustomerID, AtType: "TroubleTicket",
	}
	if t.ResolvedAt != nil {
		s := t.ResolvedAt.Format(rfc3339)
		d.ResolutionDate = &s
	}
	d.ExpectedResolutionDate = formatDate(t.ExpectedResolutionDate)
	d.SLABreachDate = formatDate(t.SLABreachedAt)
	if t.OrderID != "" {
		d.RelatedEntity = append(d.RelatedEntity, relatedEntityDTO{ID: t.OrderID, Role: "productOrder", ReferredType: "ProductOrder"})
	}
	if t.ServiceOrderID != "" {
		d.RelatedEntity = append(d.RelatedEntity, relatedEntityDTO{ID: t.ServiceOrderID, Role: "serviceOrder", ReferredType: "ServiceOrder"})
	}
	return d
}

func formatDate(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format(rfc3339)
	return &s
}

// patchDTO is the body of PATCH troubleTicket/{id}.
type patchDTO struct {
	Status             string `json:"status"`
	StatusChangeReason string `json:"statusChangeReason"`
	Resolution         string `json:"resolution"`
	ResolutionCode     string `json:"resolutionCode"`
}

func (d patchDTO) toRequest(id string) domain.TransitionRequest {
	return domain.TransitionRequest{ID: id, To: d.Status, Reason: d.StatusChangeReason, Resolution: d.Resolution, ResolutionCode: d.ResolutionCode}
}
