package repository

import (
	"time"

	"tmf/services/appointment/internal/core/domain"
)

// TechnicianModel is the technicians row.
type TechnicianModel struct {
	ID   string `gorm:"primaryKey"`
	Name string
}

// TableName is the table of the model.
func (TechnicianModel) TableName() string { return "technicians" }

// AppointmentModel is the appointments row.
type AppointmentModel struct {
	ID           string `gorm:"primaryKey;type:uuid"`
	TechnicianID string
	SlotStart    time.Time
	SlotEnd      time.Time
	Status       string
	CustomerID   string
	OrderID      string
	PlaceID      string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// TableName is the table of the model.
func (AppointmentModel) TableName() string { return "appointments" }

// appointmentRow is an appointment read together with the id of its work order.
type appointmentRow struct {
	AppointmentModel
	WorkOrderID string
}

func (r appointmentRow) toDomain() *domain.Appointment {
	return &domain.Appointment{
		ID: r.ID, TechnicianID: r.TechnicianID, Start: r.SlotStart.UTC(), End: r.SlotEnd.UTC(),
		Status: r.Status, CustomerID: r.CustomerID, OrderID: r.OrderID, PlaceID: r.PlaceID,
		WorkOrderID: r.WorkOrderID, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
	}
}

func appointmentModel(a *domain.Appointment) AppointmentModel {
	return AppointmentModel{
		ID: a.ID, TechnicianID: a.TechnicianID, SlotStart: a.Start, SlotEnd: a.End, Status: a.Status,
		CustomerID: a.CustomerID, OrderID: a.OrderID, PlaceID: a.PlaceID, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
}

// WorkOrderModel is the work_orders row.
type WorkOrderModel struct {
	ID             string `gorm:"primaryKey;type:uuid"`
	AppointmentID  string `gorm:"type:uuid"`
	TechnicianID   string
	WorkType       string
	State          string
	ScheduledStart time.Time
	ScheduledEnd   time.Time
	OrderID        string
	CompletedAt    *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// TableName is the table of the model.
func (WorkOrderModel) TableName() string { return "work_orders" }

func (m WorkOrderModel) toDomain() *domain.WorkOrder {
	w := &domain.WorkOrder{
		ID: m.ID, AppointmentID: m.AppointmentID, TechnicianID: m.TechnicianID, WorkType: m.WorkType,
		State: m.State, ScheduledStart: m.ScheduledStart.UTC(), ScheduledEnd: m.ScheduledEnd.UTC(),
		OrderID: m.OrderID, CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
	}
	if m.CompletedAt != nil {
		t := m.CompletedAt.UTC()
		w.CompletedAt = &t
	}
	return w
}

func workOrderModel(w *domain.WorkOrder) WorkOrderModel {
	return WorkOrderModel{
		ID: w.ID, AppointmentID: w.AppointmentID, TechnicianID: w.TechnicianID, WorkType: w.WorkType,
		State: w.State, ScheduledStart: w.ScheduledStart, ScheduledEnd: w.ScheduledEnd, OrderID: w.OrderID,
		CompletedAt: w.CompletedAt, CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt,
	}
}
