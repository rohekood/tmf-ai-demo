// Package repository stores Promotions in PostgreSQL through GORM.
package repository

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/services/promotion/internal/core/domain"
	"tmf/services/promotion/internal/core/ports"
)

// PromotionRepo implements ports.PromotionRepository.
type PromotionRepo struct{ db *gorm.DB }

// NewPromotionRepo returns a repository over db.
func NewPromotionRepo(db *gorm.DB) *PromotionRepo { return &PromotionRepo{db: db} }

var _ ports.PromotionRepository = (*PromotionRepo)(nil)

// Create inserts the promotion, its pattern and its actions.
func (r *PromotionRepo) Create(ctx context.Context, p *domain.Promotion) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	model := promotionModel(p)
	if err := tx.Create(&model).Error; err != nil {
		return err
	}
	return insertChildren(tx, p)
}

func insertChildren(tx *gorm.DB, p *domain.Promotion) error {
	patterns, actions := patternModels(p)
	if len(patterns) > 0 {
		if err := tx.Create(&patterns).Error; err != nil {
			return err
		}
	}
	if len(actions) > 0 {
		return tx.Create(&actions).Error
	}
	return nil
}

// Get returns the promotion with its pattern and actions in the order they were written.
func (r *PromotionRepo) Get(ctx context.Context, id string) (*domain.Promotion, error) {
	return r.get(GetTx(ctx, r.db), id)
}

// GetForUpdate is Get with the promotion's row locked until the transaction ends.
func (r *PromotionRepo) GetForUpdate(ctx context.Context, id string) (*domain.Promotion, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return nil, err
	}
	return r.get(tx.Clauses(clause.Locking{Strength: "UPDATE"}), id)
}

func (r *PromotionRepo) get(db *gorm.DB, id string) (*domain.Promotion, error) {
	var model PromotionModel
	if err := db.First(&model, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	// The children are read on a session without the row lock clause.
	plain := db.Session(&gorm.Session{NewDB: true})
	var patterns []PatternModel
	if err := plain.Where("promotion_id = ?", id).Order("position").Find(&patterns).Error; err != nil {
		return nil, err
	}
	var actions []ActionModel
	if err := plain.Where("promotion_id = ?", id).Order("pattern_position, position").Find(&actions).Error; err != nil {
		return nil, err
	}
	return model.toDomain(patterns, actions), nil
}

// List returns one page, newest first, and the number of matches. The children of the whole page
// are read with two queries.
func (r *PromotionRepo) List(ctx context.Context, f ports.ListFilter) ([]*domain.Promotion, int, error) {
	db := GetTx(ctx, r.db)
	query := db.Model(&PromotionModel{})
	if f.LifecycleStatus != "" {
		query = query.Where("lifecycle_status = ?", f.LifecycleStatus)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var models []PromotionModel
	if err := query.Order("created_at DESC, id").Offset(f.Offset).Limit(f.Limit).Find(&models).Error; err != nil {
		return nil, 0, err
	}
	ids := make([]string, len(models))
	for i, m := range models {
		ids[i] = m.ID
	}
	var patterns []PatternModel
	if err := db.Where("promotion_id IN ?", ids).Order("promotion_id, position").Find(&patterns).Error; err != nil {
		return nil, 0, err
	}
	var actions []ActionModel
	if err := db.Where("promotion_id IN ?", ids).Order("promotion_id, pattern_position, position").Find(&actions).Error; err != nil {
		return nil, 0, err
	}
	patternsOf := map[string][]PatternModel{}
	for _, pt := range patterns {
		patternsOf[pt.PromotionID] = append(patternsOf[pt.PromotionID], pt)
	}
	actionsOf := map[string][]ActionModel{}
	for _, a := range actions {
		actionsOf[a.PromotionID] = append(actionsOf[a.PromotionID], a)
	}
	out := make([]*domain.Promotion, len(models))
	for i, m := range models {
		out[i] = m.toDomain(patternsOf[m.ID], actionsOf[m.ID])
	}
	return out, int(total), nil
}

// Update replaces the writable columns of p.ID and its whole pattern and action lists.
func (r *PromotionRepo) Update(ctx context.Context, p *domain.Promotion) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	model := promotionModel(p)
	result := tx.Model(&PromotionModel{}).Where("id = ?", p.ID).
		Select("name", "description", "promotion_type", "lifecycle_status", "valid_for_start", "valid_for_end", "last_update").
		Updates(&model)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	// The actions go with their patterns (ON DELETE CASCADE).
	if err := tx.Delete(&PatternModel{}, "promotion_id = ?", p.ID).Error; err != nil {
		return err
	}
	return insertChildren(tx, p)
}

// Delete removes the promotion and, by cascade, its pattern and actions.
func (r *PromotionRepo) Delete(ctx context.Context, id string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	result := tx.Delete(&PromotionModel{}, "id = ?", id)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}
