// Package repository stores technicians, appointments and work orders in PostgreSQL through GORM.
package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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

// ListTechnicians returns every technician, by id, with their shifts and coverage areas.
func (r *Repo) ListTechnicians(ctx context.Context) ([]domain.Technician, error) {
	return r.read(ctx, "", false)
}

// GetTechnician returns one technician or domain.ErrNotFound.
func (r *Repo) GetTechnician(ctx context.Context, id string) (*domain.Technician, error) {
	return r.oneTechnician(ctx, id, false)
}

// LockTechnicianShared reads one technician like GetTechnician, with the row locked FOR SHARE:
// bookings share it, UpdateTechnician (FOR UPDATE) waits for them and they wait for it. The shifts
// and areas are read after the lock is held, so they are the committed state of any edit that ran
// first. It needs a transaction.
func (r *Repo) LockTechnicianShared(ctx context.Context, id string) (*domain.Technician, error) {
	if _, err := WriteTx(ctx); err != nil {
		return nil, err
	}
	return r.oneTechnician(ctx, id, true)
}

func (r *Repo) oneTechnician(ctx context.Context, id string, lock bool) (*domain.Technician, error) {
	techs, err := r.read(ctx, id, lock)
	if err != nil {
		return nil, err
	}
	if len(techs) == 0 {
		return nil, domain.ErrNotFound
	}
	return &techs[0], nil
}

// read reads the technicians (one when id is set) and attaches shifts and areas; lock takes the
// technician rows FOR SHARE first.
func (r *Repo) read(ctx context.Context, id string, lock bool) ([]domain.Technician, error) {
	db := GetTx(ctx, r.db)
	filter := func(q *gorm.DB, column string) *gorm.DB {
		if id == "" {
			return q
		}
		return q.Where(column+" = ?", id)
	}
	var models []TechnicianModel
	find := filter(db.Order("id"), "id")
	if lock {
		find = find.Clauses(clause.Locking{Strength: "SHARE"})
	}
	if err := find.Find(&models).Error; err != nil {
		return nil, err
	}
	var shifts []ShiftModel
	if err := filter(db.Order("technician_id, weekday, start_minute"), "technician_id").Find(&shifts).Error; err != nil {
		return nil, err
	}
	var areas []AreaModel
	if err := filter(db.Order("technician_id, area"), "technician_id").Find(&areas).Error; err != nil {
		return nil, err
	}
	out := make([]domain.Technician, len(models))
	index := map[string]int{}
	for i, m := range models {
		out[i] = domain.Technician{ID: m.ID, Name: m.Name, Shifts: []domain.Shift{}, Areas: []string{}}
		index[m.ID] = i
	}
	for _, s := range shifts {
		t := &out[index[s.TechnicianID]]
		t.Shifts = append(t.Shifts, domain.Shift{Weekday: time.Weekday(s.Weekday), Start: s.StartMinute, End: s.EndMinute})
	}
	for _, a := range areas {
		t := &out[index[a.TechnicianID]]
		t.Areas = append(t.Areas, a.Area)
	}
	return out, nil
}

// CreateTechnician inserts the technician with its shifts and coverage areas; a taken id is
// domain.ErrAlreadyExists.
func (r *Repo) CreateTechnician(ctx context.Context, t *domain.Technician) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	if err := tx.Create(&TechnicianModel{ID: t.ID, Name: t.Name}).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return domain.ErrAlreadyExists
		}
		return err
	}
	return replaceAvailability(tx, t)
}

// UpdateTechnician replaces the name, shifts and coverage areas. The technician row is locked
// first, so two concurrent replacements run one after the other instead of colliding on the keys
// of the rows they delete and insert.
//
// The lock is FOR UPDATE on purpose, not FOR NO KEY UPDATE: the stronger mode conflicts with the
// key share lock that a foreign key check takes on the technician row, so any insert that
// references the technician (an appointment, a shift) also queues behind an open edit, besides the
// bookings that take FOR SHARE (LockTechnicianShared). The key itself is never changed.
func (r *Repo) UpdateTechnician(ctx context.Context, t *domain.Technician) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	var m TechnicianModel
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&m, "id = ?", t.ID).Error; err != nil {
		return notFound(err)
	}
	if err := tx.Model(&m).Update("name", t.Name).Error; err != nil {
		return err
	}
	if err := tx.Delete(&ShiftModel{}, "technician_id = ?", t.ID).Error; err != nil {
		return err
	}
	if err := tx.Delete(&AreaModel{}, "technician_id = ?", t.ID).Error; err != nil {
		return err
	}
	return replaceAvailability(tx, t)
}

// replaceAvailability inserts the shifts and areas of t (its rows were deleted or never existed).
func replaceAvailability(tx *gorm.DB, t *domain.Technician) error {
	if len(t.Shifts) > 0 {
		rows := make([]ShiftModel, len(t.Shifts))
		for i, s := range t.Shifts {
			rows[i] = ShiftModel{TechnicianID: t.ID, Weekday: int(s.Weekday), StartMinute: s.Start, EndMinute: s.End}
		}
		if err := tx.Create(&rows).Error; err != nil {
			return err
		}
	}
	if len(t.Areas) > 0 {
		rows := make([]AreaModel, len(t.Areas))
		for i, a := range t.Areas {
			rows[i] = AreaModel{TechnicianID: t.ID, Area: a}
		}
		return tx.Create(&rows).Error
	}
	return nil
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

// orderLiveIndex is the partial unique index (migration 000006) that lets a product order hold one
// live appointment.
const orderLiveIndex = "appointments_order_live_key"

// violatesOrderIndex reports whether a unique violation is the one on orderLiveIndex (and not the
// technician and slot index).
func violatesOrderIndex(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.ConstraintName == orderLiveIndex
}

// CreateAppointment inserts the appointment and its work order. The partial unique index on
// (technician_id, slot_start) over the appointments that are not cancelled is the double-booking guard: a second insert for the same
// technician and slot fails with domain.ErrSlotUnavailable, whatever raced it. The partial unique
// index on order_id over the same rows lets an order hold one live appointment: a second one
// fails with domain.ErrOrderAlreadyBooked, even when two bookings of different slots race.
func (r *Repo) CreateAppointment(ctx context.Context, a *domain.Appointment, w *domain.WorkOrder) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	am := appointmentModel(a)
	if err := tx.Create(&am).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			if violatesOrderIndex(err) {
				return domain.ErrOrderAlreadyBooked
			}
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
	for column, value := range map[string]string{"order_id": f.OrderID, "status": f.Status, "customer_id": f.CustomerID} {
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
