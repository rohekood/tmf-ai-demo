// Package repository stores technicians, appointments and work orders in PostgreSQL through GORM.
package repository

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

// Repo implements ports.Repository.
type Repo struct{ db *gorm.DB }

// NewRepo returns a repository over db.
func NewRepo(db *gorm.DB) *Repo { return &Repo{db: db} }

var _ ports.Repository = (*Repo)(nil)

// ListTechnicians returns every technician, by id.
func (r *Repo) ListTechnicians(ctx context.Context) ([]domain.Technician, error) {
	var models []TechnicianModel
	if err := GetTx(ctx, r.db).Order("id").Find(&models).Error; err != nil {
		return nil, err
	}
	out := make([]domain.Technician, len(models))
	for i, m := range models {
		out[i] = domain.Technician{ID: m.ID, Name: m.Name}
	}
	return out, nil
}

// GetTechnician returns one technician or domain.ErrNotFound.
func (r *Repo) GetTechnician(ctx context.Context, id string) (*domain.Technician, error) {
	var m TechnicianModel
	if err := GetTx(ctx, r.db).First(&m, "id = ?", id).Error; err != nil {
		return nil, notFound(err)
	}
	return &domain.Technician{ID: m.ID, Name: m.Name}, nil
}

// BookedSlots returns the live (not cancelled) bookings whose slot starts in [from, to).
func (r *Repo) BookedSlots(ctx context.Context, from, to time.Time) ([]domain.BookedSlot, error) {
	var models []AppointmentModel
	err := GetTx(ctx, r.db).Select("slot_start", "technician_id").
		Where("slot_start >= ? AND slot_start < ? AND status <> ?", from, to, domain.AppointmentCancelled).Find(&models).Error
	if err != nil {
		return nil, err
	}
	out := make([]domain.BookedSlot, len(models))
	for i, m := range models {
		out[i] = domain.BookedSlot{Start: m.SlotStart.UTC(), TechnicianID: m.TechnicianID}
	}
	return out, nil
}

// CreateAppointment inserts the appointment and its work order. The partial unique index on
// (technician_id, slot_start) over the appointments that are not cancelled is the double-booking guard: a second insert for the same
// technician and slot fails with domain.ErrSlotUnavailable, whatever raced it.
func (r *Repo) CreateAppointment(ctx context.Context, a *domain.Appointment, w *domain.WorkOrder) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	am := appointmentModel(a)
	if err := tx.Create(&am).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return domain.ErrSlotUnavailable
		}
		return err
	}
	wm := workOrderModel(w)
	if err := tx.Create(&wm).Error; err != nil {
		return err
	}
	a.WorkOrderID = w.ID
	return nil
}

// appointments selects appointments with the id of their work order.
func appointments(db *gorm.DB) *gorm.DB {
	return db.Model(&AppointmentModel{}).Select("appointments.*, w.id AS work_order_id").
		Joins("LEFT JOIN work_orders w ON w.appointment_id = appointments.id")
}

// GetAppointment returns one appointment or domain.ErrNotFound.
func (r *Repo) GetAppointment(ctx context.Context, id string) (*domain.Appointment, error) {
	var row appointmentRow
	if err := appointments(GetTx(ctx, r.db)).Where("appointments.id = ?", id).Take(&row).Error; err != nil {
		return nil, notFound(err)
	}
	return row.toDomain(), nil
}

// ListAppointments returns one page, newest slot first, and the number of matches.
func (r *Repo) ListAppointments(ctx context.Context, f ports.AppointmentFilter) ([]*domain.Appointment, int, error) {
	query := GetTx(ctx, r.db).Model(&AppointmentModel{})
	for column, value := range map[string]string{"order_id": f.OrderID, "status": f.Status} {
		if value != "" {
			query = query.Where("appointments."+column+" = ?", value)
		}
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []appointmentRow
	err := appointments(query.Session(&gorm.Session{})).Order("appointments.slot_start DESC, appointments.id").
		Offset(f.Offset).Limit(f.Limit).Find(&rows).Error
	if err != nil {
		return nil, 0, err
	}
	out := make([]*domain.Appointment, len(rows))
	for i, row := range rows {
		out[i] = row.toDomain()
	}
	return out, int(total), nil
}

// GetWorkOrder returns one work order or domain.ErrNotFound.
func (r *Repo) GetWorkOrder(ctx context.Context, id string) (*domain.WorkOrder, error) {
	var m WorkOrderModel
	if err := GetTx(ctx, r.db).First(&m, "id = ?", id).Error; err != nil {
		return nil, notFound(err)
	}
	return m.toDomain(), nil
}

// LockWorkOrderByAppointment reads the work order of the appointment FOR UPDATE on the context's
// transaction.
func (r *Repo) LockWorkOrderByAppointment(ctx context.Context, appointmentID string) (*domain.WorkOrder, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return nil, err
	}
	var m WorkOrderModel
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&m, "appointment_id = ?", appointmentID).Error; err != nil {
		return nil, notFound(err)
	}
	return m.toDomain(), nil
}

// LockWorkOrder reads the work order FOR UPDATE on the context's transaction.
func (r *Repo) LockWorkOrder(ctx context.Context, id string) (*domain.WorkOrder, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return nil, err
	}
	var m WorkOrderModel
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&m, "id = ?", id).Error; err != nil {
		return nil, notFound(err)
	}
	return m.toDomain(), nil
}

// ListWorkOrders returns one page, newest first, and the number of matches.
func (r *Repo) ListWorkOrders(ctx context.Context, f ports.WorkOrderFilter) ([]*domain.WorkOrder, int, error) {
	query := GetTx(ctx, r.db).Model(&WorkOrderModel{})
	for column, value := range map[string]string{"order_id": f.OrderID, "state": f.State, "appointment_id": f.AppointmentID} {
		if value != "" {
			query = query.Where(column+" = ?", value)
		}
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var models []WorkOrderModel
	if err := query.Order("created_at DESC, id").Offset(f.Offset).Limit(f.Limit).Find(&models).Error; err != nil {
		return nil, 0, err
	}
	out := make([]*domain.WorkOrder, len(models))
	for i, m := range models {
		out[i] = m.toDomain()
	}
	return out, int(total), nil
}

// UpdateWorkOrder writes the state, technician, schedule, completion time and update time of the
// work order.
func (r *Repo) UpdateWorkOrder(ctx context.Context, w *domain.WorkOrder) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	m := workOrderModel(w)
	result := tx.Model(&WorkOrderModel{}).Where("id = ?", w.ID).
		Select("state", "technician_id", "scheduled_start", "scheduled_end", "completed_at", "updated_at").Updates(&m)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SetAppointmentStatus changes the status of an appointment.
func (r *Repo) SetAppointmentStatus(ctx context.Context, id, status string, at time.Time) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	result := tx.Model(&AppointmentModel{}).Where("id = ?", id).Updates(map[string]any{"status": status, "updated_at": at})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// MoveAppointment gives the appointment another technician and slot. The unique index decides a
// race with a booking or another move: the loser gets domain.ErrSlotUnavailable.
func (r *Repo) MoveAppointment(ctx context.Context, id, technicianID string, start, end, at time.Time) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	result := tx.Model(&AppointmentModel{}).Where("id = ?", id).Updates(map[string]any{
		"technician_id": technicianID, "slot_start": start, "slot_end": end, "updated_at": at,
	})
	if errors.Is(result.Error, gorm.ErrDuplicatedKey) {
		return domain.ErrSlotUnavailable
	}
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func notFound(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.ErrNotFound
	}
	return err
}
