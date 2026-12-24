// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("order-decomposition")

type postgresRepo struct{ db *gorm.DB }

// NewRepository returns the PostgreSQL repository.
func NewRepository(db *gorm.DB) ports.Repository { return &postgresRepo{db: db} }

// withUser runs fn in a transaction whose first statement sets app.current_user, so the audit
// trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md s.5).
func (r *postgresRepo) withUser(ctx context.Context, fn func(tx *gorm.DB) error) error {
	user := audituser.FromContext(ctx, systemUser)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

func toRow(d domain.Decomposition) DecompositionTable {
	// Marshalling plain structs and slices of strings cannot fail.
	so, _ := json.Marshal(d.ServiceOrder)
	unmapped, _ := json.Marshal(d.UnmappedItems)
	return DecompositionTable{
		ID: d.ID, OrderID: d.OrderID, SagaID: d.SagaID, CustomerID: d.CustomerID,
		ServiceOrder: string(so), UnmappedItems: string(unmapped), CreatedAt: d.CreatedAt, UpdatedAt: d.CreatedAt,
	}
}

// SaveDecomposition inserts the decomposition; the unique order_id makes a redelivery a no-op, and
// the outbox row is written only when the insert took place, in the same transaction.
func (r *postgresRepo) SaveDecomposition(ctx context.Context, d domain.Decomposition, evt *domain.OutboxEvent) (bool, error) {
	row := toRow(d)
	stored := false
	err := r.withUser(ctx, func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "order_id"}}, DoNothing: true}).Create(&row)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		stored = true
		if evt == nil {
			return nil
		}
		return tx.Create(&OutboxTable{
			ID: evt.ID, Topic: evt.Topic, Payload: evt.Payload, Status: evt.Status, CreatedAt: evt.CreatedAt,
			Headers: outboxHeaders(ctx),
		}).Error
	})
	if err != nil {
		return false, fmt.Errorf("db save decomposition failed: %w", err)
	}
	return stored, nil
}

// outboxHeaders returns the headers stored on the outbox row, per the GAP-012 contract
// (docs/design/01_architecture_eda.md s.4.2): a JSON object with the keys user, X-User-ID (the
// acting user) and X-Correlation-ID (of the message being handled). The Authorization bearer token
// is never stored, because the row sits at rest in the database; the relay re-attaches only these
// keys. nil when ctx holds none.
func outboxHeaders(ctx context.Context) []byte {
	headers := map[string]string{}
	user, _ := ctx.Value(rabbitmq.ContextKeyUserID).(string)
	if user == "" {
		user, _ = ctx.Value(rabbitmq.ContextKeyUser).(string)
	}
	if user != "" {
		headers[rabbitmq.HeaderUser] = user
		headers[rabbitmq.HeaderUserID] = user
	}
	if corr, _ := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); corr != "" {
		headers[rabbitmq.HeaderCorrelationID] = corr
	}
	if len(headers) == 0 {
		return nil
	}
	// Marshalling a map[string]string cannot fail.
	b, _ := json.Marshal(headers)
	return b
}

func (r *postgresRepo) PruneOutbox(ctx context.Context, before time.Time) (int64, error) {
	res := r.db.WithContext(ctx).Where("status = ? AND created_at < ?", domain.OutboxStatusPublished, before).Delete(&OutboxTable{})
	if res.Error != nil {
		return 0, fmt.Errorf("db prune outbox failed: %w", res.Error)
	}
	return res.RowsAffected, nil
}
