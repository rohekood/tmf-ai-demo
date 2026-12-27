package postgres

import (
	"context"
	"time"
	"tmf/services/party-management/internal/domain"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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

// relayTimeout bounds one claimed batch (the transaction holding the row locks). The transaction
// is detached from the worker's context so a shutdown right after a successful publish can still
// record it; a batch is at most the worker's batch size of publishes, each bounded by the
// publisher's confirm wait.
const relayTimeout = 2 * time.Minute

// Relay claims up to limit PENDING events, oldest first, with SELECT ... FOR UPDATE SKIP LOCKED
// inside a transaction, calls publish for each and marks the ones it published PUBLISHED in that
// same transaction. The row locks are held until the commit, so replicas relaying the same table
// take disjoint rows and an event is never published by two replicas at once. An event whose
// publish returns an error stays PENDING and is retried by a later batch. If the transaction
// cannot commit (or marking fails, which aborts it), every event of the batch stays PENDING and
// is published again: delivery is at-least-once. A cancelled ctx (shutdown) stops the batch
// before the next event; what was already published is still committed.
func (r *OutboxRepository) Relay(ctx context.Context, limit int, publish func(context.Context, domain.OutboxEvent) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	txCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), relayTimeout)
	defer cancel()
	return r.db.WithContext(txCtx).Transaction(func(tx *gorm.DB) error {
		var rows []outboxEventModel
		err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("status = ?", domain.StatusPending).
			Order("created_at asc").
			Limit(limit).
			Find(&rows).Error
		if err != nil {
			return err
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return nil
			}
			if publish(ctx, row.toDomain()) != nil {
				continue
			}
			err := tx.Model(&outboxEventModel{}).
				Where("id = ?", row.ID).
				Updates(map[string]any{
					"status":       domain.StatusPublished,
					"processed_at": gorm.Expr("NOW()"),
				}).Error
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many it
// removed; PENDING and FAILED rows are never deleted. It makes the repository the store of
// pkg/outbox's Pruner. Like Relay it owns its transaction: outbox_events has no audit trigger.
func (r *OutboxRepository) PruneOutbox(ctx context.Context, before time.Time) (int64, error) {
	var removed int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Where("status = ? AND created_at < ?", domain.StatusPublished, before).Delete(&outboxEventModel{})
		removed = res.RowsAffected
		return res.Error
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}
