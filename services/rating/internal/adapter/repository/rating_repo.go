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

// CreateCharges inserts the charges in one statement; the unique key on (order_id, item_key,
// type) is the idempotency: a charge whose key is stored is skipped by ON CONFLICT DO NOTHING and
// is not counted.
func (r *Repo) CreateCharges(ctx context.Context, charges []domain.Charge) (int64, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return 0, err
	}
	rows := make([]ChargeModel, len(charges))
	for i, c := range charges {
		rows[i] = chargeModel(c)
	}
	res := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "order_id"}, {Name: "item_key"}, {Name: "type"}},
		DoNothing: true,
	}).Create(&rows)
	return res.RowsAffected, res.Error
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
