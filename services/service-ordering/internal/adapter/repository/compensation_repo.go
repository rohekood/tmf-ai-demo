package repository

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/services/service-ordering/internal/core/domain"
)

// CreateCompensation stores the compensation unless its external id has a row.
func (r *Repo) CreateCompensation(ctx context.Context, c domain.Compensation) (bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return false, err
	}
	row := CompensationModel{
		ExternalID: c.ExternalID, ActivationExternalID: c.ActivationExternalID, ServiceOrderID: c.ServiceOrderID, ItemID: c.ItemID,
		State: c.State, Attempts: c.Attempts, Reason: c.Reason, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
	}
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	return res.RowsAffected == 1, res.Error
}

// FindCompensation returns the compensation with the external id, domain.ErrNotFound when there is none.
func (r *Repo) FindCompensation(ctx context.Context, externalID string, forUpdate bool) (domain.Compensation, error) {
	q := GetTx(ctx, r.db)
	if forUpdate {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var m CompensationModel
	err := q.First(&m, "external_id = ?", externalID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Compensation{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Compensation{}, err
	}
	if forUpdate {
		var customerID string
		if err := GetTx(ctx, r.db).Model(&OrderModel{}).Where("id = ?", m.ServiceOrderID).Pluck("customer_id", &customerID).Error; err != nil {
			return domain.Compensation{}, err
		}
		if err := actAsSystemIfAnonymised(ctx, customerID); err != nil {
			return domain.Compensation{}, err
		}
	}
	return m.toDomain(), nil
}

// SaveCompensation stores the state, attempts, reason and update time of the compensation.
func (r *Repo) SaveCompensation(ctx context.Context, c domain.Compensation) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	res := tx.Model(&CompensationModel{}).Where("external_id = ?", c.ExternalID).
		Updates(map[string]any{"state": c.State, "attempts": c.Attempts, "reason": c.Reason, "updated_at": c.UpdatedAt})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// ListStaleCompensations returns the ids of the compensations still requested since before cutoff.
func (r *Repo) ListStaleCompensations(ctx context.Context, cutoff time.Time, limit int) ([]string, error) {
	var ids []string
	err := GetTx(ctx, r.db).Model(&CompensationModel{}).
		Where("state = ? AND updated_at < ?", domain.CompensationRequested, cutoff).
		Order("updated_at, external_id").Limit(limit).Pluck("external_id", &ids).Error
	return ids, err
}
