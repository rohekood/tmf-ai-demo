package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/qualification/internal/core/domain"
)

const (
	outboxPollInterval = 500 * time.Millisecond
	outboxBatchSize    = 10
	// outboxPublishTimeout is how long the worker waits for one publish before it
	// abandons the attempt. It does not interrupt the publisher: a blocked socket
	// write ignores the context, so the stalled call is left running (see publish).
	outboxPublishTimeout = 10 * time.Second
	// outboxLease must exceed a full batch of timed-out publishes
	// (outboxBatchSize * outboxPublishTimeout = 100s) so a live worker's claim is
	// not reclaimed under it.
	outboxLease = 2 * time.Minute
	// outboxMarkTimeout bounds the short follow-up statements (mark/release).
	outboxMarkTimeout = 5 * time.Second
)

// EventPublisher is the part of rabbitmq.Publisher the worker needs.
type EventPublisher interface {
	Publish(ctx context.Context, exchange, routingKey string, body any) error
}

// OutboxWorker relays outbox_events rows to the broker using claim-then-publish:
//
//  1. a single short statement claims a batch (PENDING, or IN_FLIGHT with an
//     expired lease) by setting status IN_FLIGHT and lease_until, using
//     FOR UPDATE SKIP LOCKED so replicas claim disjoint rows;
//  2. the events are published with no transaction or row lock held, so a
//     stalled broker can never pin database locks;
//  3. each published row is marked PUBLISHED in its own short statement.
//
// A crash (or a stalled publish) leaves rows IN_FLIGHT until the lease expires,
// after which they are reclaimed and published again. Delivery is therefore
// at-least-once; consumers are idempotent (SaveResult).
type OutboxWorker struct {
	db        *sql.DB
	publisher EventPublisher
	exchange  string
	logger    *slog.Logger
	claimSQL  string
	// publishTimeout is the per-event wait before a publish is abandoned.
	publishTimeout time.Duration
	// lease is how long a claim is valid.
	lease time.Duration
	// stalled is true while an abandoned publish call is still running; the
	// worker claims nothing meanwhile so at most one such call (and goroutine)
	// can exist.
	stalled atomic.Bool
}

// claimOutboxSQL claims a batch and returns it. $1 = batch size, $2 = lease seconds.
const claimOutboxSQL = `
	UPDATE outbox_events SET status = 'IN_FLIGHT', lease_until = NOW() + make_interval(secs => $2)
	WHERE id IN (
		SELECT id FROM outbox_events
		WHERE status = 'PENDING' OR (status = 'IN_FLIGHT' AND lease_until < NOW())
		ORDER BY created_at ASC
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	)
	RETURNING id, routing_key, payload, headers
`

func NewOutboxWorker(db *sql.DB, publisher EventPublisher, exchange string, logger *slog.Logger) *OutboxWorker {
	return &OutboxWorker{db: db, publisher: publisher, exchange: exchange, logger: logger, claimSQL: claimOutboxSQL,
		publishTimeout: outboxPublishTimeout, lease: outboxLease}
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

// ProcessBatch claims up to one batch, publishes it and marks the successfully
// published events PUBLISHED. Events that fail to publish are released back to
// PENDING (or, if the release fails, retried when their lease expires).
func (w *OutboxWorker) ProcessBatch(ctx context.Context) error {
	if w.stalled.Load() {
		w.logger.Warn("Skipping outbox batch: a previous publish is still stalled")
		return nil
	}
	events, err := w.claim(ctx)
	if err != nil {
		return err
	}

	for _, e := range events {
		if err := w.publish(ctx, e); err != nil {
			w.logger.Error("Failed to publish outbox event", "id", e.ID, "error", err)
			w.release(ctx, e.ID)
			continue
		}
		if err := w.markPublished(ctx, e.ID); err != nil {
			return err
		}
	}
	return nil
}

// claim moves a batch to IN_FLIGHT and commits immediately (one statement).
func (w *OutboxWorker) claim(ctx context.Context) ([]domain.OutboxEvent, error) {
	rows, err := w.db.QueryContext(ctx, w.claimSQL, outboxBatchSize, w.lease.Seconds())
	if err != nil {
		return nil, fmt.Errorf("claim outbox events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var events []domain.OutboxEvent
	for rows.Next() {
		var e domain.OutboxEvent
		if err := rows.Scan(&e.ID, &e.RoutingKey, &e.Payload, &e.Headers); err != nil {
			return nil, fmt.Errorf("scan outbox event: %w", err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate outbox events: %w", err)
	}
	return events, nil
}

// markPublished records a successful publish. It outlives ctx cancellation so a
// shutdown does not leave a delivered event to be sent again.
func (w *OutboxWorker) markPublished(ctx context.Context, id string) error {
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboxMarkTimeout)
	defer cancel()
	if _, err := w.db.ExecContext(mctx,
		`UPDATE outbox_events SET status = $1, processed_at = NOW(), lease_until = NULL WHERE id = $2`,
		domain.OutboxStatusPublished, id,
	); err != nil {
		return fmt.Errorf("mark outbox event %s published: %w", id, err)
	}
	return nil
}

// release returns a failed event to PENDING so the next tick retries it
// immediately instead of waiting for the lease. Best effort: on failure the
// lease expiry reclaims the row.
func (w *OutboxWorker) release(ctx context.Context, id string) {
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboxMarkTimeout)
	defer cancel()
	if _, err := w.db.ExecContext(mctx,
		`UPDATE outbox_events SET status = $1, lease_until = NULL WHERE id = $2 AND status = $3`,
		domain.OutboxStatusPending, id, domain.OutboxStatusInFlight,
	); err != nil {
		w.logger.Error("Failed to release outbox event; it will be reclaimed when its lease expires", "id", id, "error", err)
	}
}

// publish relays one event and waits at most publishTimeout. The publisher call
// runs in its own goroutine because amqp091's PublishWithContext only checks the
// context before a blocking socket write and our publisher serialises on a
// mutex that ignores it: ctx cannot interrupt a stalled call. On timeout the
// call is abandoned (it may still complete later; the row is then redelivered,
// which is safe because consumers are idempotent) and stalled stays set until it
// returns, so no further batch is claimed and at most one goroutine is leaked.
func (w *OutboxWorker) publish(ctx context.Context, e domain.OutboxEvent) error {
	pubCtx, cancel := context.WithTimeout(publishContext(ctx, e.Headers), w.publishTimeout)
	defer cancel()

	done := make(chan error, 1)
	w.stalled.Store(true)
	go func() {
		err := w.publisher.Publish(pubCtx, w.exchange, e.RoutingKey, e.Payload)
		w.stalled.Store(false)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-pubCtx.Done():
		return fmt.Errorf("publish abandoned: %w", pubCtx.Err())
	}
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
