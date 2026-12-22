package postgres

import (
	"context"

	"tmf/services/customer-management/internal/domain"

	"gorm.io/gorm"
)

// FetchPending lists PENDING events, oldest first, without claiming them. The production relay
// path is OutboxRepository.Relay (FOR UPDATE SKIP LOCKED); tests use this to inspect the table.
func (r *OutboxRepository) FetchPending(ctx context.Context, limit int) ([]domain.OutboxEvent, error) {
	var models []outboxEventModel
	err := r.db.WithContext(ctx).
		Where("status = ?", "PENDING").
		Order("created_at ASC").
		Limit(limit).
		Find(&models).Error
	return mapSlice(models, outboxEventModel.toDomain), err
}

// MarkAsProcessed marks one event PUBLISHED outside a relay batch (test setup).
func (r *OutboxRepository) MarkAsProcessed(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).
		Model(&outboxEventModel{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"status":       "PUBLISHED",
			"processed_at": gorm.Expr("NOW()"),
		}).Error
}
