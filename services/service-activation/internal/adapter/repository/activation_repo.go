// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/services/service-activation/internal/core/domain"
	"tmf/services/service-activation/internal/core/ports"
)

// Repo is the PostgreSQL repository.
type Repo struct{ db *gorm.DB }

var _ ports.Repository = (*Repo)(nil)

// NewRepo returns the repository over db.
func NewRepo(db *gorm.DB) *Repo { return &Repo{db: db} }

// CreateActivation inserts the activation unless its external id has one (the unique key makes a
// redelivery a no-op) and returns the stored row.
func (r *Repo) CreateActivation(ctx context.Context, a domain.Activation) (domain.Activation, bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Activation{}, false, err
	}
	m := toModel(a)
	res := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "external_id"}}, DoNothing: true}).Create(&m)
	if res.Error != nil {
		return domain.Activation{}, false, fmt.Errorf("db create activation failed: %w", res.Error)
	}
	if res.RowsAffected == 1 {
		return a, true, nil
	}
	var stored ActivationModel
	if err := tx.First(&stored, "external_id = ?", a.ExternalID).Error; err != nil {
		return domain.Activation{}, false, fmt.Errorf("db read activation failed: %w", err)
	}
	return stored.toDomain(), false, nil
}

// LockActivation reads the activation FOR UPDATE.
func (r *Repo) LockActivation(ctx context.Context, id string) (domain.Activation, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Activation{}, err
	}
	var m ActivationModel
	err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&m, "id = ?", id).Error
	return found(m, err)
}

// SaveResult stores the outcome of a.
func (r *Repo) SaveResult(ctx context.Context, a domain.Activation) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	m := toModel(a)
	err = tx.Model(&ActivationModel{}).Where("id = ?", a.ID).Updates(map[string]any{
		"state": m.State, "reason": m.Reason, "configuration_ref": m.ConfigurationRef,
		"test_result": m.TestResult, "test_detail": m.TestDetail, "rolled_back": m.RolledBack,
		"completed_at": m.CompletedAt, "updated_at": m.UpdatedAt,
	}).Error
	if err != nil {
		return fmt.Errorf("db save activation result failed: %w", err)
	}
	return nil
}

// GetActivation reads one activation.
func (r *Repo) GetActivation(ctx context.Context, id string) (domain.Activation, error) {
	var m ActivationModel
	err := GetTx(ctx, r.db).First(&m, "id = ?", id).Error
	return found(m, err)
}

// ListActivations lists activations newest first.
func (r *Repo) ListActivations(ctx context.Context, f domain.Filter, offset, limit int) ([]domain.Activation, int, error) {
	q := GetTx(ctx, r.db).Model(&ActivationModel{})
	if f.ServiceOrderID != "" {
		q = q.Where("service_order_id = ?", f.ServiceOrderID)
	}
	if f.State != "" {
		q = q.Where("state = ?", f.State)
	}
	// Session makes q safe to run twice: Count must not leak its SELECT into the page query.
	q = q.Session(&gorm.Session{})
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("db count activations failed: %w", err)
	}
	var rows []ActivationModel
	if err := q.Order("created_at DESC, id").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("db list activations failed: %w", err)
	}
	out := make([]domain.Activation, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, int(total), nil
}

func found(m ActivationModel, err error) (domain.Activation, error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Activation{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Activation{}, fmt.Errorf("db read activation failed: %w", err)
	}
	return m.toDomain(), nil
}

// FindActivationByExternalID reads the activation with the external id.
func (r *Repo) FindActivationByExternalID(ctx context.Context, externalID string) (domain.Activation, error) {
	var m ActivationModel
	err := GetTx(ctx, r.db).First(&m, "external_id = ?", externalID).Error
	return found(m, err)
}

// CreateDeactivation inserts the deactivation unless its external id has one (the unique key makes
// a redelivery a no-op) and returns the stored row.
func (r *Repo) CreateDeactivation(ctx context.Context, d domain.Deactivation) (domain.Deactivation, bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Deactivation{}, false, err
	}
	m := toDeactivationModel(d)
	res := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "external_id"}}, DoNothing: true}).Create(&m)
	if res.Error != nil {
		return domain.Deactivation{}, false, fmt.Errorf("db create deactivation failed: %w", res.Error)
	}
	if res.RowsAffected == 1 {
		return d, true, nil
	}
	var stored DeactivationModel
	if err := tx.First(&stored, "external_id = ?", d.ExternalID).Error; err != nil {
		return domain.Deactivation{}, false, fmt.Errorf("db read deactivation failed: %w", err)
	}
	return stored.toDomain(), false, nil
}

// LockDeactivation reads the deactivation FOR UPDATE.
func (r *Repo) LockDeactivation(ctx context.Context, id string) (domain.Deactivation, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Deactivation{}, err
	}
	var m DeactivationModel
	err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&m, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Deactivation{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Deactivation{}, fmt.Errorf("db read deactivation failed: %w", err)
	}
	return m.toDomain(), nil
}

// SaveDeactivation stores the outcome of d.
func (r *Repo) SaveDeactivation(ctx context.Context, d domain.Deactivation) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	m := toDeactivationModel(d)
	err = tx.Model(&DeactivationModel{}).Where("id = ?", d.ID).Updates(map[string]any{
		"state": m.State, "reason": m.Reason, "configuration_ref": m.ConfigurationRef,
		"completed_at": m.CompletedAt, "updated_at": m.UpdatedAt,
	}).Error
	if err != nil {
		return fmt.Errorf("db save deactivation result failed: %w", err)
	}
	return nil
}

// ListStaleActivations lists the activations still requested whose last update is before the time.
func (r *Repo) ListStaleActivations(ctx context.Context, before time.Time, limit int) ([]domain.Activation, error) {
	var rows []ActivationModel
	err := GetTx(ctx, r.db).Where("state = ? AND updated_at < ?", domain.StateRequested, before).
		Order("updated_at, id").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("db list stale activations failed: %w", err)
	}
	out := make([]domain.Activation, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, nil
}

// ListStaleDeactivations lists the deactivations still requested whose last update is before the time.
func (r *Repo) ListStaleDeactivations(ctx context.Context, before time.Time, limit int) ([]domain.Deactivation, error) {
	var rows []DeactivationModel
	err := GetTx(ctx, r.db).Where("state = ? AND updated_at < ?", domain.StateRequested, before).
		Order("updated_at, id").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("db list stale deactivations failed: %w", err)
	}
	out := make([]domain.Deactivation, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, nil
}

// DeferActivation moves the last update of a still requested activation to at.
func (r *Repo) DeferActivation(ctx context.Context, id string, at time.Time) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	err = tx.Model(&ActivationModel{}).Where("id = ? AND state = ?", id, domain.StateRequested).
		Update("updated_at", at).Error
	if err != nil {
		return fmt.Errorf("db defer activation failed: %w", err)
	}
	return nil
}

// DeferDeactivation moves the last update of a still requested deactivation to at.
func (r *Repo) DeferDeactivation(ctx context.Context, id string, at time.Time) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	err = tx.Model(&DeactivationModel{}).Where("id = ? AND state = ?", id, domain.StateRequested).
		Update("updated_at", at).Error
	if err != nil {
		return fmt.Errorf("db defer deactivation failed: %w", err)
	}
	return nil
}
