package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"tmf/pkg/erasure"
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
// at-least-once; consumers are idempotent (the use case's CreateIfAbsent).
type OutboxWorker struct {
	db        *sql.DB
	tm        *TxManager
	publisher EventPublisher
	exchange  string
	logger    *slog.Logger
	claimSQL  string
	// publishTimeout is the per-event wait before a publish is abandoned.
	publishTimeout time.Duration
	// lease is how long a claim is valid.
	lease time.Duration
	// inFlightPublishes counts publish calls still running (a call that returned is
	// not counted; an abandoned one is until it returns). The worker
	// claims nothing while it is non-zero, and a batch stops at its first
	// abandoned publish, so at most one such call (and goroutine) exists.
	inFlightPublishes atomic.Int32
}

// errPublishAbandoned marks a publish that hit its timeout while the call was
// still running.
var errPublishAbandoned = errors.New("publish abandoned")

// errPublishInterrupted marks a publish given up on because the parent context
// was cancelled (shutdown), not because the broker was slow. The call may still
// be running, exactly as after a timeout.
var errPublishInterrupted = errors.New("publish interrupted by shutdown")

// claimOutboxSQL claims a batch and returns it. $1 = batch size, $2 = lease seconds.
// Each claimed row gets a fresh claim_token: it identifies this claim, so a later
// mark/release only applies while the row has not been reclaimed by someone else.
const claimOutboxSQL = `
	UPDATE outbox_events SET status = 'IN_FLIGHT', lease_until = NOW() + make_interval(secs => $2),
		claim_token = gen_random_uuid()
	WHERE id IN (
		SELECT id FROM outbox_events
		WHERE status = 'PENDING' OR (status = 'IN_FLIGHT' AND lease_until < NOW())
		ORDER BY created_at ASC
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	)
	RETURNING id, routing_key, payload, headers, claim_token
`

func NewOutboxWorker(db *sql.DB, publisher EventPublisher, exchange string, logger *slog.Logger) *OutboxWorker {
	return &OutboxWorker{db: db, tm: NewTxManager(db), publisher: publisher, exchange: exchange, logger: logger, claimSQL: claimOutboxSQL,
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
	if w.inFlightPublishes.Load() > 0 {
		w.logger.Warn("Skipping outbox batch: a previous publish is still stalled")
		return nil
	}
	events, err := w.claim(ctx)
	if err != nil {
		return err
	}

	for i, e := range events {
		if err := w.publish(ctx, e); err != nil {
			interrupted := errors.Is(err, errPublishInterrupted)
			if interrupted {
				// Shutdown, not a stalled broker: do not alarm on it.
				w.logger.Warn("Outbox publish interrupted by shutdown; event will be redelivered", "id", e.ID, "error", err)
			} else {
				w.logger.Error("Failed to publish outbox event", "id", e.ID, "error", err)
			}
			w.release(ctx, e)
			if interrupted || errors.Is(err, errPublishAbandoned) {
				// The publisher is stalled (or we are shutting down): every further
				// publish would queue behind it, each leaking a goroutine. Stop and
				// hand the rest back.
				for _, rest := range events[i+1:] {
					w.release(ctx, rest)
				}
				return nil
			}
			continue
		}
		if err := w.markPublished(ctx, e); err != nil {
			return err
		}
	}
	return nil
}

// claim moves a batch to IN_FLIGHT and commits immediately (one statement, in a short
// transaction that attributes the change to the system user).
func (w *OutboxWorker) claim(ctx context.Context) ([]domain.OutboxEvent, error) {
	var events []domain.OutboxEvent
	err := w.tm.RunAs(ctx, SystemUser, func(ctx context.Context) (err error) {
		events, err = w.claimOn(ctx)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("claim outbox events: %w", err)
	}
	return events, nil
}

// claimOn runs the claim statement on the transaction in ctx (an UPDATE ... RETURNING, so it
// takes WriteTx: without a transaction the change would be audited as the database login).
func (w *OutboxWorker) claimOn(ctx context.Context) ([]domain.OutboxEvent, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, w.claimSQL, outboxBatchSize, w.lease.Seconds())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var events []domain.OutboxEvent
	for rows.Next() {
		var e domain.OutboxEvent
		if err := rows.Scan(&e.ID, &e.RoutingKey, &e.Payload, &e.Headers, &e.ClaimToken); err != nil {
			return nil, fmt.Errorf("scan outbox event: %w", err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate outbox events: %w", err)
	}
	return events, nil
}

// execAsSystem runs one worker statement in its own short transaction attributed to the system
// user (the relay acts for the service, not for the user an event was raised for).
func (w *OutboxWorker) execAsSystem(ctx context.Context, query string, args ...any) (sql.Result, error) {
	var res sql.Result
	err := w.tm.RunAs(ctx, SystemUser, func(ctx context.Context) (err error) {
		res, err = w.execOn(ctx, query, args...)
		return err
	})
	return res, err
}

// execOn runs one worker statement on the transaction in ctx, through WriteTx.
func (w *OutboxWorker) execOn(ctx context.Context, query string, args ...any) (sql.Result, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return nil, err
	}
	return tx.ExecContext(ctx, query, args...)
}

// markPublished records a successful publish. It outlives ctx cancellation so a
// shutdown does not leave a delivered event to be sent again. It only applies
// while e's claim is still current: if the lease expired and another worker
// reclaimed the row, that worker owns it (and will deliver it again), so this
// one leaves it alone.
func (w *OutboxWorker) markPublished(ctx context.Context, e domain.OutboxEvent) error {
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboxMarkTimeout)
	defer cancel()
	res, err := w.execAsSystem(mctx,
		`UPDATE outbox_events SET status = $1, processed_at = NOW(), lease_until = NULL, claim_token = NULL
		 WHERE id = $2 AND claim_token = $3 AND status = $4`,
		domain.OutboxStatusPublished, e.ID, e.ClaimToken, domain.OutboxStatusInFlight,
	)
	if err != nil {
		return fmt.Errorf("mark outbox event %s published: %w", e.ID, err)
	}
	w.warnIfLeaseLost(res, e.ID, "mark published")
	return nil
}

// release returns a failed event to PENDING so the next tick retries it
// immediately instead of waiting for the lease. Best effort: on failure the
// lease expiry reclaims the row. Like markPublished it only applies to the
// current claim, so it cannot release a row another worker now holds.
func (w *OutboxWorker) release(ctx context.Context, e domain.OutboxEvent) {
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboxMarkTimeout)
	defer cancel()
	res, err := w.execAsSystem(mctx,
		`UPDATE outbox_events SET status = $1, lease_until = NULL, claim_token = NULL
		 WHERE id = $2 AND claim_token = $3 AND status = $4`,
		domain.OutboxStatusPending, e.ID, e.ClaimToken, domain.OutboxStatusInFlight,
	)
	if err != nil {
		w.logger.Error("Failed to release outbox event; it will be reclaimed when its lease expires", "id", e.ID, "error", err)
		return
	}
	w.warnIfLeaseLost(res, e.ID, "release")
}

// warnIfLeaseLost logs when a conditional update matched no row, i.e. the claim
// is no longer this worker's. RowsAffected cannot fail on the postgres driver.
func (w *OutboxWorker) warnIfLeaseLost(res sql.Result, id, op string) {
	if n, _ := res.RowsAffected(); n == 0 {
		w.logger.Warn("Outbox lease lost; row belongs to another claim, leaving it", "id", id, "op", op)
	}
}

// publish relays one event and waits at most publishTimeout. The publisher call
// runs in its own goroutine because amqp091's PublishWithContext only checks the
// context before a blocking socket write and our publisher serialises on a
// mutex that ignores it: ctx cannot interrupt a stalled call. On timeout the
// call is abandoned (it may still complete later; the row is then redelivered,
// which is safe because consumers are idempotent) and the error wraps
// errPublishAbandoned; if the parent ctx was cancelled instead (shutdown) it
// wraps errPublishInterrupted, which is logged as a shutdown, not a stall.
// The call stays counted in w.inFlightPublishes until it returns, so no
// further batch is claimed meanwhile; ProcessBatch also stops its own batch,
// so only this one call (and goroutine) is outstanding.
func (w *OutboxWorker) publish(ctx context.Context, e domain.OutboxEvent) error {
	// The confirmation of an erase goes to privacy.events (docs/interfaces/customer-erasure.json),
	// published with no stored headers: it must carry no user, whatever the row holds.
	exchange, base := w.exchange, publishContext(ctx, e.Headers)
	if e.RoutingKey == erasure.ConfirmationRoutingKey {
		exchange, base = erasure.ConfirmationExchange, ctx
	}
	pubCtx, cancel := context.WithTimeout(base, w.publishTimeout)
	defer cancel()

	done := make(chan error, 1)
	w.inFlightPublishes.Add(1)
	go func() {
		err := w.publisher.Publish(pubCtx, exchange, e.RoutingKey, e.Payload)
		w.inFlightPublishes.Add(-1)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-pubCtx.Done():
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errPublishInterrupted, ctx.Err())
		}
		return fmt.Errorf("%w: %w", errPublishAbandoned, pubCtx.Err())
	}
}

// publishContext rebuilds the propagation context from stored headers. Only
// the correlation ID, user and X-User-ID are honoured: the Authorization header is never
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
	if v := headers[rabbitmq.HeaderUserID]; v != "" {
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, v)
	}
	return ctx
}
