package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/qualification/internal/core/domain"
)

const (
	outboxPollInterval = 500 * time.Millisecond
	outboxBatchSize    = 10
	// outboxPublishTimeout bounds one publish so a stalled broker cannot keep the
	// batch transaction (and its row locks) open indefinitely.
	outboxPublishTimeout = 10 * time.Second
)

// EventPublisher is the part of rabbitmq.Publisher the worker needs.
type EventPublisher interface {
	Publish(ctx context.Context, exchange, routingKey string, body any) error
}

// OutboxWorker relays PENDING outbox_events rows to the broker. Each batch runs
// in one transaction that selects rows FOR UPDATE SKIP LOCKED, so several
// replicas never publish the same row, and a crash after publish but before
// commit only causes a redelivery (at-least-once).
type OutboxWorker struct {
	db        *sql.DB
	publisher EventPublisher
	exchange  string
	logger    *slog.Logger
	fetchSQL  string
	// publishTimeout is the per-event publish deadline.
	publishTimeout time.Duration
}

// fetchPendingSQL locks the batch it reads; SKIP LOCKED lets concurrent
// workers take disjoint rows instead of blocking or double-publishing.
const fetchPendingSQL = `
	SELECT id, routing_key, payload, headers
	FROM outbox_events
	WHERE status = $1
	ORDER BY created_at ASC
	LIMIT $2
	FOR UPDATE SKIP LOCKED
`

func NewOutboxWorker(db *sql.DB, publisher EventPublisher, exchange string, logger *slog.Logger) *OutboxWorker {
	return &OutboxWorker{db: db, publisher: publisher, exchange: exchange, logger: logger, fetchSQL: fetchPendingSQL, publishTimeout: outboxPublishTimeout}
}

// Start polls until ctx is cancelled.
func (w *OutboxWorker) Start(ctx context.Context) {
	ticker := time.NewTicker(outboxPollInterval)
	defer ticker.Stop()

	w.logger.Info("Starting Outbox Worker")
	for {
		select {
		case <-ctx.Done():
			w.logger.Info("Stopping Outbox Worker")
			return
		case <-ticker.C:
			if err := w.ProcessBatch(ctx); err != nil {
				w.logger.Error("Outbox worker error", "error", err)
			}
		}
	}
}

// ProcessBatch publishes up to one batch of pending events and marks the
// successfully published ones PUBLISHED. Events that fail to publish stay
// PENDING and are retried on the next tick.
func (w *OutboxWorker) ProcessBatch(ctx context.Context) error {
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin outbox transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, w.fetchSQL, domain.OutboxStatusPending, outboxBatchSize)
	if err != nil {
		return fmt.Errorf("fetch pending outbox events: %w", err)
	}

	var events []domain.OutboxEvent
	for rows.Next() {
		var e domain.OutboxEvent
		if err := rows.Scan(&e.ID, &e.RoutingKey, &e.Payload, &e.Headers); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan outbox event: %w", err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate outbox events: %w", err)
	}
	_ = rows.Close()

	for _, e := range events {
		if err := w.publish(ctx, e); err != nil {
			w.logger.Error("Failed to publish outbox event", "id", e.ID, "error", err)
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE outbox_events SET status = $1, processed_at = NOW() WHERE id = $2`,
			domain.OutboxStatusPublished, e.ID,
		); err != nil {
			return fmt.Errorf("mark outbox event %s published: %w", e.ID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit outbox transaction: %w", err)
	}
	return nil
}

// publish relays one event under the per-publish timeout.
func (w *OutboxWorker) publish(ctx context.Context, e domain.OutboxEvent) error {
	pubCtx, cancel := context.WithTimeout(publishContext(ctx, e.Headers), w.publishTimeout)
	defer cancel()
	return w.publisher.Publish(pubCtx, w.exchange, e.RoutingKey, e.Payload)
}

// publishContext rebuilds the propagation context from stored headers. Only
// the correlation ID and user are honoured: the Authorization header is never
// stored nor replayed.
func publishContext(ctx context.Context, raw json.RawMessage) context.Context {
	var headers map[string]string
	if err := json.Unmarshal(raw, &headers); err != nil {
		return ctx
	}
	if v := headers[rabbitmq.HeaderCorrelationID]; v != "" {
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, v)
	}
	if v := headers[rabbitmq.HeaderUser]; v != "" {
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, v)
	}
	return ctx
}
