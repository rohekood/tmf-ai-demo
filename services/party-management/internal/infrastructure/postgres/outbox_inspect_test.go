package postgres

import (
	"context"

	"tmf/services/party-management/internal/domain"

	"gorm.io/gorm"
)

// FetchPending lists PENDING events, oldest first, without claiming them. The production relay
// path is OutboxRepository.Relay (FOR UPDATE SKIP LOCKED); tests use this to inspect the table.
func (r *OutboxRepository) FetchPending(ctx context.Context, limit int) ([]domain.OutboxEvent, error) {
	var rows []outboxEventModel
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

// MarkAsProcessed marks one event PUBLISHED outside a relay batch (test setup).
func (r *OutboxRepository) MarkAsProcessed(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).
		Model(&outboxEventModel{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"status":       domain.StatusPublished,
			"processed_at": gorm.Expr("NOW()"),
		}).Error
}
