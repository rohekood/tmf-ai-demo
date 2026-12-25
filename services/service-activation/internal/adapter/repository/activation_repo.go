// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"errors"
	"fmt"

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
