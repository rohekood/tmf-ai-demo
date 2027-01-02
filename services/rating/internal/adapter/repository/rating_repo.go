// Package repository stores the charge records in PostgreSQL through GORM.
package repository

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/core/ports"
)

// Repo implements ports.Repository.
type Repo struct{ db *gorm.DB }

// NewRepo returns a repository over db.
func NewRepo(db *gorm.DB) *Repo { return &Repo{db: db} }

var _ ports.Repository = (*Repo)(nil)

// CreateCharges inserts each charge that is not stored yet and returns the ones it inserted, in
// order; the unique key on (order_id, item_key, type) is the idempotency: a charge whose key is
// stored is skipped by ON CONFLICT DO NOTHING and is not returned, so the caller announces exactly
// what was inserted. One statement per charge (an order has a handful), all on the context's
// transaction, because a batched insert cannot say which rows it skipped. This one-INSERT-per-charge
// shape fits the callers (an order has a handful of items, and a usage record is one charge per
// call); a future bulk-import path must not reuse it unchanged (one round trip per row), and needs
// its own batched statement (INSERT ... RETURNING on the conflict key).
func (r *Repo) CreateCharges(ctx context.Context, charges []domain.Charge) ([]domain.Charge, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return nil, err
	}
	var inserted []domain.Charge
	for _, c := range charges {
		row := chargeModel(c)
		res := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "order_id"}, {Name: "item_key"}, {Name: "type"}},
			DoNothing: true,
		}).Create(&row)
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected == 1 {
			inserted = append(inserted, c)
		}
	}
	return inserted, nil
}

// OrderRated reports whether the order has a charge stored.
func (r *Repo) OrderRated(ctx context.Context, orderID string) (bool, error) {
	var n int64
	if err := GetTx(ctx, r.db).Model(&ChargeModel{}).Where("order_id = ?", orderID).Limit(1).Count(&n).Error; err != nil {
		return false, err
	}
	return n > 0, nil
}

// GetCharge returns one charge or domain.ErrNotFound.
func (r *Repo) GetCharge(ctx context.Context, id string) (domain.Charge, error) {
	var m ChargeModel
	if err := GetTx(ctx, r.db).First(&m, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return domain.Charge{}, domain.ErrNotFound
		}
		return domain.Charge{}, err
	}
	return m.toDomain(), nil
}

// ListCharges returns a page of the customer's charges (free usage, a stored zero charge, is not one), newest first, and their total.
func (r *Repo) ListCharges(ctx context.Context, customerID string, offset, limit int) ([]domain.Charge, int64, error) {
	q := GetTx(ctx, r.db).Model(&ChargeModel{}).Where("customer_id = ? AND net_minor > 0", customerID)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []ChargeModel
	if err := q.Order("rated_at DESC, order_id, item_key, type, id").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	out := make([]domain.Charge, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, total, nil
}

// CreateUsageCharge inserts the usage charge; the unique key on usage_id is the idempotency: a
// charge whose usage id is stored is skipped by ON CONFLICT DO NOTHING and reported as not inserted.
func (r *Repo) CreateUsageCharge(ctx context.Context, c domain.Charge) (bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return false, err
	}
	row := chargeModel(c)
	res := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "usage_id"}}, DoNothing: true}).Create(&row)
	return res.RowsAffected == 1, res.Error
}

// GetUsageCharge returns the charge of a usage record or domain.ErrNotFound.
func (r *Repo) GetUsageCharge(ctx context.Context, usageID string) (domain.Charge, error) {
	var m ChargeModel
	if err := GetTx(ctx, r.db).First(&m, "usage_id = ?", usageID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return domain.Charge{}, domain.ErrNotFound
		}
		return domain.Charge{}, err
	}
	return m.toDomain(), nil
}
