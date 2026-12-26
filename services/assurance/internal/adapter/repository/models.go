package repository

import (
	"time"

	"tmf/services/assurance/internal/core/domain"
)

// TicketModel is the trouble_tickets row.
type TicketModel struct {
	ID                 string `gorm:"primaryKey;type:uuid"`
	Name               string
	Description        string
	Severity           string
	TicketType         string
	Source             string
	SourceKey          string
	Status             string
	OrderID            string
	ServiceOrderID     string
	SagaID             string
	CustomerID         string
	StatusChangeReason string
	Resolution         string
	ResolutionCode     string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	ResolvedAt         *time.Time
	// ExpectedResolutionDate is the SLA due date; SLABreachedAt when the monitor marked the breach.
	ExpectedResolutionDate *time.Time
	SLABreachedAt          *time.Time
}

// TableName is the table of the model.
func (TicketModel) TableName() string { return "trouble_tickets" }

func ticketModel(t domain.Ticket) TicketModel {
	return TicketModel{
		ID: t.ID, Name: t.Name, Description: t.Description, Severity: t.Severity, TicketType: t.TicketType,
		Source: t.Source, SourceKey: t.SourceKey, Status: t.Status, OrderID: t.OrderID, ServiceOrderID: t.ServiceOrderID,
		SagaID: t.SagaID, CustomerID: t.CustomerID, StatusChangeReason: t.StatusChangeReason,
		Resolution: t.Resolution, ResolutionCode: t.ResolutionCode,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt, ResolvedAt: t.ResolvedAt,
		ExpectedResolutionDate: t.ExpectedResolutionDate, SLABreachedAt: t.SLABreachedAt,
	}
}

func (m TicketModel) toDomain() domain.Ticket {
	t := domain.Ticket{
		ID: m.ID, Name: m.Name, Description: m.Description, Severity: m.Severity, TicketType: m.TicketType,
		Source: m.Source, SourceKey: m.SourceKey, Status: m.Status, OrderID: m.OrderID, ServiceOrderID: m.ServiceOrderID,
		SagaID: m.SagaID, CustomerID: m.CustomerID, StatusChangeReason: m.StatusChangeReason,
		Resolution: m.Resolution, ResolutionCode: m.ResolutionCode,
		CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
	}
	t.ResolvedAt = utc(m.ResolvedAt)
	t.ExpectedResolutionDate = utc(m.ExpectedResolutionDate)
	t.SLABreachedAt = utc(m.SLABreachedAt)
	return t
}

// utc is the pointer to the UTC time of p, nil for nil.
func utc(p *time.Time) *time.Time {
	if p == nil {
		return nil
	}
	u := p.UTC()
	return &u
}
