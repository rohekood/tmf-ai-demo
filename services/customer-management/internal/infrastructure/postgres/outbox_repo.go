package postgres

import (
	"context"
	"tmf/services/customer-management/internal/domain"

	"gorm.io/gorm"
)

type OutboxRepository struct {
	db *gorm.DB
}

func NewOutboxRepository(db *gorm.DB) *OutboxRepository {
	return &OutboxRepository{db: db}
}

func (r *OutboxRepository) Save(ctx context.Context, event *domain.OutboxEvent) error {
	m := outboxEventToModel(*event)
	return GetTx(ctx, r.db).Create(&m).Error
}

func (r *OutboxRepository) FetchPending(ctx context.Context, limit int) ([]domain.OutboxEvent, error) {
	var models []outboxEventModel
	err := r.db.WithContext(ctx).
		Where("status = ?", "PENDING").
		Order("created_at ASC").
		Limit(limit).
		Find(&models).Error
	return mapSlice(models, outboxEventModel.toDomain), err
}

func (r *OutboxRepository) MarkAsProcessed(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).
		Model(&outboxEventModel{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"status":       "PUBLISHED",
			"processed_at": gorm.Expr("NOW()"),
		}).Error
}
