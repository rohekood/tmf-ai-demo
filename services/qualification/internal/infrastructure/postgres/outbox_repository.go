package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"
)

type outboxRepository struct {
	db *sql.DB
}

// NewOutboxRepository creates the PostgreSQL-backed outbox_events writer.
func NewOutboxRepository(db *sql.DB) ports.OutboxRepository {
	return &outboxRepository{db: db}
}

// Add stores event as PENDING (unless it says otherwise) on the transaction in ctx; without one
// it fails with ErrNoTransaction.
func (r *outboxRepository) Add(ctx context.Context, event domain.OutboxEvent) error {
	headers := event.Headers
	if len(headers) == 0 {
		headers = json.RawMessage(`{}`)
	}
	status := event.Status
	if status == "" {
		status = domain.OutboxStatusPending
	}
	createdAt := event.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO outbox_events (id, routing_key, payload, headers, status, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, event.ID, event.RoutingKey, []byte(event.Payload), []byte(headers), status, createdAt)
	if err != nil {
		return fmt.Errorf("failed to insert outbox event: %w", err)
	}
	return nil
}
