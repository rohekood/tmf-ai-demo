package postgres

import (
	"context"
	"tmf/services/party-management/internal/domain"

	"gorm.io/gorm"
)

type OutboxRepository struct {
	db *gorm.DB
}

func NewOutboxRepository(db *gorm.DB) *OutboxRepository {
	return &OutboxRepository{db: db}
}

func (r *OutboxRepository) Save(ctx context.Context, event *domain.OutboxEvent) error {
	tx := GetTx(ctx, r.db)
	row := outboxToModel(*event)
	if err := tx.Create(&row).Error; err != nil {
		return err
	}
	event.CreatedAt = row.CreatedAt
	return nil
}

func (r *OutboxRepository) FetchPending(ctx context.Context, limit int) ([]domain.OutboxEvent, error) {
	var rows []outboxEventModel
	// TODO: Add SKIP LOCKED for concurrency
	err := r.db.WithContext(ctx).
		Where("status = ?", domain.StatusPending).
		Order("created_at asc").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	events := make([]domain.OutboxEvent, len(rows))
	for i, row := range rows {
		events[i] = row.toDomain()
	}
	return events, nil
}

func (r *OutboxRepository) MarkAsProcessed(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).
		Model(&outboxEventModel{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"status":       domain.StatusPublished,
			"processed_at": gorm.Expr("NOW()"),
		}).Error
}
