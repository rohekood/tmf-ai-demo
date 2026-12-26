// Package repository stores the trouble tickets in PostgreSQL through GORM.
package repository

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/core/ports"
)

// Repo implements ports.Repository.
type Repo struct{ db *gorm.DB }

// NewRepo returns a repository over db.
func NewRepo(db *gorm.DB) *Repo { return &Repo{db: db} }

var _ ports.Repository = (*Repo)(nil)

// CreateTicket inserts the ticket unless its source key has one already (the partial unique index
// on source_key), in which case that ticket is returned. A concurrent insert of the same source key
// waits for the first transaction, then inserts nothing. A manual ticket has no key and is
// always inserted.
func (r *Repo) CreateTicket(ctx context.Context, t domain.Ticket) (domain.Ticket, bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Ticket{}, false, err
	}
	row := ticketModel(t)
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if res.Error != nil {
		return domain.Ticket{}, false, res.Error
	}
	if res.RowsAffected == 0 {
		var existing TicketModel
		if err := GetTx(ctx, r.db).First(&existing, "source_key = ?", t.SourceKey).Error; err != nil {
			return domain.Ticket{}, false, err
		}
		return existing.toDomain(), false, nil
	}
	return t, true, nil
}

// FindTicket returns the ticket with the id. forUpdate locks its row, so concurrent transitions of
// it take turns.
func (r *Repo) FindTicket(ctx context.Context, id string, forUpdate bool) (domain.Ticket, error) {
	q := GetTx(ctx, r.db)
	if forUpdate {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var m TicketModel
	err := q.First(&m, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Ticket{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Ticket{}, err
	}
	return m.toDomain(), nil
}

// SaveTransition stores the status change of t.
func (r *Repo) SaveTransition(ctx context.Context, t domain.Ticket) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	res := tx.Model(&TicketModel{}).Where("id = ?", t.ID).Updates(map[string]any{
		"status": t.Status, "status_change_reason": t.StatusChangeReason, "resolution": t.Resolution,
		"resolution_code": t.ResolutionCode, "updated_at": t.UpdatedAt, "resolved_at": t.ResolvedAt,
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// ListTickets returns one page of the tickets matching the filter, newest first, with the total.
func (r *Repo) ListTickets(ctx context.Context, f domain.TicketFilter) ([]domain.Ticket, int64, error) {
	q := GetTx(ctx, r.db).Model(&TicketModel{})
	for column, v := range map[string]string{
		"status": f.Status, "source": f.Source, "order_id": f.OrderID,
		"service_order_id": f.ServiceOrderID, "customer_id": f.CustomerID,
	} {
		if v != "" {
			q = q.Where(column+" = ?", v)
		}
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []TicketModel
	if err := q.Order("created_at DESC, id").Offset(f.Offset).Limit(f.Limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	out := make([]domain.Ticket, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, total, nil
}

// overdue selects the open tickets whose SLA due date passed before now and that were not marked.
func overdue(q *gorm.DB, now time.Time) *gorm.DB {
	return q.Where("status IN ? AND expected_resolution_date < ? AND sla_breached_at IS NULL",
		[]string{domain.StatusAcknowledged, domain.StatusInProgress}, now)
}

// ListOverdue returns the ids of the overdue tickets, the longest overdue first, without locking them.
func (r *Repo) ListOverdue(ctx context.Context, now time.Time, limit int) ([]string, error) {
	var ids []string
	err := overdue(GetTx(ctx, r.db).Model(&TicketModel{}), now).
		Order("expected_resolution_date, id").Limit(limit).Pluck("id", &ids).Error
	return ids, err
}

// LockOverdue locks the ticket's row if it is still overdue. SKIP LOCKED makes a row somebody else
// holds count as not found instead of waiting for it.
func (r *Repo) LockOverdue(ctx context.Context, id string, now time.Time) (domain.Ticket, error) {
	var m TicketModel
	err := overdue(GetTx(ctx, r.db).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}), now).
		First(&m, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Ticket{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Ticket{}, err
	}
	return m.toDomain(), nil
}

// SaveBreach stores the breach date of t. Nothing else changes: the status and its date stay.
func (r *Repo) SaveBreach(ctx context.Context, t domain.Ticket) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	res := tx.Model(&TicketModel{}).Where("id = ?", t.ID).UpdateColumn("sla_breached_at", t.SLABreachedAt)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}
