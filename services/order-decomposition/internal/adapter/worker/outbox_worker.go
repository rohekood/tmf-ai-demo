package worker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/adapter/repository"
	"tmf/services/order-decomposition/internal/core/domain"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// OutboxWorker relays PENDING outbox_events rows to the broker (at-least-once); see processEvents
// for how a batch is claimed.
type OutboxWorker struct {
	db           *gorm.DB
	publisher    rabbitmq.Publisher
	exchangeName string
	now          func() time.Time // the clock of the held-warning rate limit; tests replace it
	heldLog      heldLog
}

func NewOutboxWorker(db *gorm.DB, pub rabbitmq.Publisher, exchangeName string) *OutboxWorker {
	return &OutboxWorker{db: db, publisher: pub, exchangeName: exchangeName, now: time.Now}
}

func (w *OutboxWorker) Start(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.processEvents(ctx)
		}
	}
}

const (
	// batchSize is how many events one poll claims.
	batchSize = 10
	// batchTimeout bounds one claimed batch (the transaction holding the row locks). The
	// transaction is detached from the worker's context so a shutdown right after a successful
	// publish can still record it; a batch is at most batchSize publishes, each bounded by the
	// publisher's confirm wait.
	batchTimeout = 2 * time.Minute
	// holdBackoff is how long a row whose publish failed (unroutable or a broker error) is left
	// alone: its next_attempt_at moves this far ahead, so the claim skips it and rows behind it
	// are not starved. It is also the longest a held command waits after a queue gets bound.
	holdBackoff = 10 * time.Second
)

// relayedHeaders are the only stored header keys the relay re-attaches (docs/design/01 s.4.2,
// GAP-012). Any other stored key, in particular an Authorization, is deliberately not replayed.
var relayedHeaders = []string{rabbitmq.HeaderUser, rabbitmq.HeaderUserID, rabbitmq.HeaderCorrelationID}

// publishContext returns ctx carrying the allow-listed stored headers under the keys the
// publisher reads. Unparseable or empty headers leave ctx unchanged.
func publishContext(ctx context.Context, stored []byte) context.Context {
	var headers map[string]string
	if len(stored) == 0 || json.Unmarshal(stored, &headers) != nil {
		return ctx
	}
	for _, k := range relayedHeaders {
		if v, ok := headers[k]; ok {
			ctx = context.WithValue(ctx, rabbitmq.Key(k), v)
		}
	}
	return ctx
}

// processEvents claims up to batchSize PENDING events that are due (next_attempt_at has passed;
// earliest due first, then oldest) with FOR UPDATE SKIP LOCKED
// inside a transaction, publishes them and marks each published one PUBLISHED in that same
// transaction. The row locks are held until the commit, so replicas polling the same table take
// disjoint rows and an event is never published by two replicas at once. A failed publish leaves
// the event PENDING for a later poll. If marking fails (which aborts the transaction) or the
// commit fails, every event of the batch stays PENDING and is published again: delivery is
// at-least-once. A cancelled ctx (shutdown) stops the batch before the next event. A failed publish
// leaves the event PENDING but pushes its next_attempt_at holdBackoff ahead, so held rows leave
// the claim window and cannot starve other routing keys.
func (w *OutboxWorker) processEvents(ctx context.Context) {
	txCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), batchTimeout)
	defer cancel()
	err := w.db.WithContext(txCtx).Transaction(func(tx *gorm.DB) error {
		// OutboxTable is the persistence model; the domain OutboxEvent carries no GORM tags.
		var events []repository.OutboxTable
		err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("status = ? AND next_attempt_at <= now()", domain.OutboxStatusPending).
			Order("next_attempt_at ASC, created_at ASC").
			Limit(batchSize).
			Find(&events).Error
		if err != nil {
			return err
		}

		for _, evt := range events {
			if ctx.Err() != nil {
				return nil
			}
			// Publish mandatory: every command this service relays must reach a consumer. Without
			// it a command published while no queue is bound (Service Ordering Management is not
			// deployed yet) is dropped by the broker, acked, and the row marked PUBLISHED.
			// The confirmation of an erase goes to privacy.events (docs/interfaces/customer-erasure.json),
			// never with a user: whatever its row holds, no identity is attached.
			exchange, pubCtx := w.exchangeName, publishContext(ctx, evt.Headers)
			if evt.Topic == erasure.ConfirmationRoutingKey {
				exchange, pubCtx = erasure.ConfirmationExchange, ctx
			}
			err := w.publisher.Publish(rabbitmq.WithMandatory(pubCtx), exchange, evt.Topic, json.RawMessage(evt.Payload))
			if errors.Is(err, rabbitmq.ErrUnroutable) {
				// Expected until a queue is bound: the row stays PENDING and is retried after
				// holdBackoff; the warning is rate-limited per routing key.
				if log, rows, age := w.heldLog.held(evt.Topic, evt.ID, evt.CreatedAt, w.now()); log {
					slog.Warn("No queue bound for outbox event, holding it", "id", evt.ID, "topic", evt.Topic,
						"exchange", exchange, "held_rows", rows, "oldest_held_age", age.Round(time.Second).String())
				}
				if err := backoff(tx, evt.ID); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				// A broker outage fails every due row each poll: log it rate-limited per routing
				// key and error class, with the count of rows failed in the window.
				class := publishErrClass(err)
				if log, rows, age := w.heldLog.seen(logKey{topic: evt.Topic, class: class}, evt.ID, evt.CreatedAt, w.now()); log {
					slog.Error("Failed to publish event", "id", evt.ID, "topic", evt.Topic, "class", class, "error", err,
						"failed_rows", rows, "oldest_failed_age", age.Round(time.Second).String())
				}
				if err := backoff(tx, evt.ID); err != nil {
					return err
				}
				continue
			}
			w.heldLog.published(evt.Topic, evt.ID, w.now())

			// Update Status using ID
			if err := tx.Model(&repository.OutboxTable{}).Where("id = ?", evt.ID).Update("status", domain.OutboxStatusPublished).Error; err != nil {
				return err
			}
		}
		return nil
	})

	if err != nil {
		slog.Error("Outbox worker error", "error", err)
	}
}

// publishErrClass groups publish errors for the failure log's rate limit, so a different failure
// (say a nack after a timeout) is not hidden behind the first one's window.
func publishErrClass(err error) string {
	switch {
	case errors.Is(err, rabbitmq.ErrNacked):
		return "nacked"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}

// backoff pushes the next_attempt_at of event id holdBackoff ahead of the database clock.
func backoff(tx *gorm.DB, id string) error {
	return tx.Model(&repository.OutboxTable{}).Where("id = ?", id).
		Update("next_attempt_at", gorm.Expr("now() + make_interval(secs => ?)", holdBackoff.Seconds())).Error
}
