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

// OrderSLAModel is the order_slas row.
type OrderSLAModel struct {
	ID         string `gorm:"primaryKey;type:uuid"`
	OrderID    string `gorm:"type:uuid"`
	SagaID     string
	CustomerID string
	Status     string
	PlacedAt   time.Time
	DueAt      time.Time
	ClosedAt   *time.Time
	BreachedAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time

	Attempts      int
	NextAttemptAt *time.Time
	Tombstone     bool
}

// TableName is the table of the model.
func (OrderSLAModel) TableName() string { return "order_slas" }

func orderSLAModel(s domain.OrderSLA) OrderSLAModel {
	return OrderSLAModel{
		ID: s.ID, OrderID: s.OrderID, SagaID: s.SagaID, CustomerID: s.CustomerID, Status: s.Status,
		PlacedAt: s.PlacedAt, DueAt: s.DueAt, ClosedAt: s.ClosedAt, BreachedAt: s.BreachedAt,
		CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt, Attempts: s.Attempts, NextAttemptAt: s.NextAttemptAt, Tombstone: s.Tombstone,
	}
}

func (m OrderSLAModel) toDomain() domain.OrderSLA {
	return domain.OrderSLA{
		ID: m.ID, OrderID: m.OrderID, SagaID: m.SagaID, CustomerID: m.CustomerID, Status: m.Status,
		PlacedAt: m.PlacedAt.UTC(), DueAt: m.DueAt.UTC(), ClosedAt: utc(m.ClosedAt), BreachedAt: utc(m.BreachedAt),
		CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(), Attempts: m.Attempts, NextAttemptAt: utc(m.NextAttemptAt), Tombstone: m.Tombstone,
	}
}

// OrderSLARepo implements ports.OrderSLARepository.
type OrderSLARepo struct{ db *gorm.DB }

// NewOrderSLARepo returns a repository over db.
func NewOrderSLARepo(db *gorm.DB) *OrderSLARepo { return &OrderSLARepo{db: db} }

var (
	_ ports.OrderSLARepository = (*OrderSLARepo)(nil)
	_ ports.OrderSLAStats      = (*OrderSLARepo)(nil)
)

// CreateOrderSLA inserts the clock unless the order has one (the unique order id): a concurrent
// insert of the same order waits for the first transaction, then inserts nothing.
func (r *OrderSLARepo) CreateOrderSLA(ctx context.Context, s domain.OrderSLA) (bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return false, err
	}
	row := orderSLAModel(s)
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	return res.RowsAffected == 1, res.Error
}

// FindOrderSLA returns the clock of the order, without locking it.
func (r *OrderSLARepo) FindOrderSLA(ctx context.Context, orderID string) (domain.OrderSLA, error) {
	var m OrderSLAModel
	err := GetTx(ctx, r.db).First(&m, "order_id = ?", orderID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.OrderSLA{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.OrderSLA{}, err
	}
	return m.toDomain(), nil
}

// LockOrderSLA locks the order's clock row until the transaction ends.
func (r *OrderSLARepo) LockOrderSLA(ctx context.Context, orderID string) (domain.OrderSLA, error) {
	var m OrderSLAModel
	err := GetTx(ctx, r.db).Clauses(clause.Locking{Strength: "UPDATE"}).First(&m, "order_id = ?", orderID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.OrderSLA{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.OrderSLA{}, err
	}
	return m.toDomain(), nil
}

// updateColumns stores the columns of s on its row.
func (r *OrderSLARepo) updateColumns(ctx context.Context, s domain.OrderSLA, cols map[string]any) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	res := tx.Model(&OrderSLAModel{}).Where("id = ?", s.ID).UpdateColumns(cols)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SaveOrderSLAClose stores the status and the close date of s (and clears the retry date of an
// order closed while it was pending, and its customer id).
func (r *OrderSLARepo) SaveOrderSLAClose(ctx context.Context, s domain.OrderSLA) error {
	return r.updateColumns(ctx, s, map[string]any{"status": s.Status, "closed_at": s.ClosedAt, "next_attempt_at": s.NextAttemptAt, "customer_id": s.CustomerID, "updated_at": s.UpdatedAt})
}

// SaveOrderSLAClassification stores the outcome of a lookup of a pending order.
func (r *OrderSLARepo) SaveOrderSLAClassification(ctx context.Context, s domain.OrderSLA) error {
	return r.updateColumns(ctx, s, map[string]any{
		"status": s.Status, "due_at": s.DueAt, "closed_at": s.ClosedAt, "attempts": s.Attempts,
		"next_attempt_at": s.NextAttemptAt, "customer_id": s.CustomerID, "updated_at": s.UpdatedAt,
	})
}

// duePending selects the pending orders whose next lookup is due.
func duePending(q *gorm.DB, now time.Time) *gorm.DB {
	return q.Where("status = ? AND next_attempt_at <= ?", domain.OrderSLAPending, now)
}

// ListPendingOrders returns the pending orders due for a lookup, oldest attempt first.
func (r *OrderSLARepo) ListPendingOrders(ctx context.Context, now time.Time, limit int) ([]domain.OrderSLA, error) {
	var ms []OrderSLAModel
	if err := duePending(GetTx(ctx, r.db), now).Order("next_attempt_at, id").Limit(limit).Find(&ms).Error; err != nil {
		return nil, err
	}
	out := make([]domain.OrderSLA, len(ms))
	for i, m := range ms {
		out[i] = m.toDomain()
	}
	return out, nil
}

// ClaimPendingOrder locks the order if it is still pending and due and moves its next attempt to
// until; SKIP LOCKED makes a row somebody else holds count as not found. Another replica's listing
// no longer finds the row, so one lookup is made per due row.
func (r *OrderSLARepo) ClaimPendingOrder(ctx context.Context, id string, now, until time.Time) (domain.OrderSLA, error) {
	var m OrderSLAModel
	err := duePending(GetTx(ctx, r.db).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}), now).
		First(&m, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.OrderSLA{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.OrderSLA{}, err
	}
	s := m.toDomain()
	s.NextAttemptAt = &until
	if err := r.updateColumns(ctx, s, map[string]any{"next_attempt_at": until}); err != nil {
		return domain.OrderSLA{}, err
	}
	return s, nil
}

// LockPendingOrder locks the order if it is still pending and claimed until claimedUntil; SKIP
// LOCKED makes a row somebody else holds count as not found.
func (r *OrderSLARepo) LockPendingOrder(ctx context.Context, id string, claimedUntil time.Time) (domain.OrderSLA, error) {
	var m OrderSLAModel
	err := GetTx(ctx, r.db).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
		Where("status = ? AND next_attempt_at = ?", domain.OrderSLAPending, claimedUntil).
		First(&m, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.OrderSLA{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.OrderSLA{}, err
	}
	return m.toDomain(), nil
}

// PendingOrderStats counts the pending orders and finds the oldest placement among them.
func (r *OrderSLARepo) PendingOrderStats(ctx context.Context) (int64, *time.Time, error) {
	var row struct {
		Count  int64
		Oldest *time.Time
	}
	err := GetTx(ctx, r.db).Model(&OrderSLAModel{}).Where("status = ?", domain.OrderSLAPending).
		Select("count(*) AS count, min(placed_at) AS oldest").Scan(&row).Error
	return row.Count, utc(row.Oldest), err
}

// SaveOrderSLABreach stores the breach date of s.
func (r *OrderSLARepo) SaveOrderSLABreach(ctx context.Context, s domain.OrderSLA) error {
	return r.updateColumns(ctx, s, map[string]any{"breached_at": s.BreachedAt, "updated_at": s.UpdatedAt})
}

// overdueOrders selects the open clocks whose due date passed before now and that were not marked.
func overdueOrders(q *gorm.DB, now time.Time) *gorm.DB {
	return q.Where("status = ? AND due_at < ? AND breached_at IS NULL", domain.OrderSLAOpen, now)
}

// ListOverdueOrders returns the ids of the overdue clocks, longest overdue first, without locking them.
func (r *OrderSLARepo) ListOverdueOrders(ctx context.Context, now time.Time, limit int) ([]string, error) {
	var ids []string
	err := overdueOrders(GetTx(ctx, r.db).Model(&OrderSLAModel{}), now).Order("due_at, id").Limit(limit).Pluck("id", &ids).Error
	return ids, err
}

// LockOverdueOrder locks the clock if it is still overdue; SKIP LOCKED makes a row somebody else
// holds count as not found instead of waiting for it.
func (r *OrderSLARepo) LockOverdueOrder(ctx context.Context, id string, now time.Time) (domain.OrderSLA, error) {
	var m OrderSLAModel
	err := overdueOrders(GetTx(ctx, r.db).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}), now).
		First(&m, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.OrderSLA{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.OrderSLA{}, err
	}
	return m.toDomain(), nil
}
