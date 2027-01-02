// Package repository stores the charge records in PostgreSQL through GORM.
package repository

import (
	"context"
	"errors"
	"time"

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
	c := m.toDomain()
	if err := r.attachReversals(ctx, []*domain.Charge{&c}); err != nil {
		return domain.Charge{}, err
	}
	return c, nil
}

// reversal is a charge_reversals row.
type reversal struct {
	ChargeID   string
	ReversedAt time.Time
}

// attachReversals sets ReversedAt on the charges that have a reversal.
func (r *Repo) attachReversals(ctx context.Context, charges []*domain.Charge) error {
	if len(charges) == 0 {
		return nil
	}
	ids := make([]string, len(charges))
	for i, c := range charges {
		ids[i] = c.ID
	}
	var rows []reversal
	if err := GetTx(ctx, r.db).Table("charge_reversals").Where("charge_id IN ?", ids).Find(&rows).Error; err != nil {
		return err
	}
	at := make(map[string]time.Time, len(rows))
	for _, row := range rows {
		at[row.ChargeID] = row.ReversedAt.UTC()
	}
	for _, c := range charges {
		c.ReversedAt = at[c.ID]
	}
	return nil
}

// OrderCharges returns the charges of the order, oldest first, reversed ones included.
func (r *Repo) OrderCharges(ctx context.Context, orderID string) ([]domain.Charge, error) {
	var rows []ChargeModel
	if err := GetTx(ctx, r.db).Where("order_id = ?", orderID).Order("rated_at, item_key, type, id").Find(&rows).Error; err != nil {
		return nil, err
	}
	return r.withReversals(ctx, rows)
}

func (r *Repo) withReversals(ctx context.Context, rows []ChargeModel) ([]domain.Charge, error) {
	out := make([]domain.Charge, len(rows))
	ptrs := make([]*domain.Charge, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
		ptrs[i] = &out[i]
	}
	if err := r.attachReversals(ctx, ptrs); err != nil {
		return nil, err
	}
	return out, nil
}

// ReverseOrderCharges inserts a reversal for every charge of the order that has none, in one
// statement: ON CONFLICT DO NOTHING on the primary key is the idempotency, and RETURNING names the
// charges this call reversed (a concurrent replica reverses the others, each charge once).
func (r *Repo) ReverseOrderCharges(ctx context.Context, orderID string, at time.Time) ([]domain.Charge, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := tx.Raw(`INSERT INTO charge_reversals (charge_id, order_id, reversed_at)
		SELECT id, order_id, ? FROM charges WHERE order_id = ?
		ON CONFLICT (charge_id) DO NOTHING RETURNING charge_id`, at.UTC(), orderID).Scan(&ids).Error; err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []ChargeModel
	if err := tx.Where("id IN ?", ids).Order("rated_at, item_key, type, id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]domain.Charge, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
		out[i].ReversedAt = at.UTC()
	}
	return out, nil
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
	out, err := r.withReversals(ctx, rows)
	if err != nil {
		return nil, 0, err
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
