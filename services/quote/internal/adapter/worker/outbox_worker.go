// Package worker holds the background jobs of the quote service: the outbox relay and the pruner
// of the cart replicas.
package worker

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/quote/internal/adapter/repository"
	"tmf/services/quote/internal/core/domain"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// OutboxWorker relays PENDING outbox_events rows to the broker (at-least-once); see processEvents
// for how a batch is claimed.
type OutboxWorker struct {
	db           *gorm.DB
	publisher    rabbitmq.Publisher
	exchangeName string
}

// NewOutboxWorker relays the outbox of db to exchangeName through pub.
func NewOutboxWorker(db *gorm.DB, pub rabbitmq.Publisher, exchangeName string) *OutboxWorker {
	return &OutboxWorker{db: db, publisher: pub, exchangeName: exchangeName}
}

// Start polls the outbox until ctx ends.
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

// publish sends one event to the service's own exchange, except the confirmation of an erase, which
// goes to privacy.events (docs/interfaces/customer-erasure.json) where Customer Management's completion
// ledger listens. The relay's own context holds no user, so no event leaves the service with the
// identity of the person it was written for; the confirmation is moreover published with a context that
// holds no values at all (cancellation only), because the broker layer copies X-User-ID, user and
// Authorization from the context into the headers and the confirmation of a customer's erasure must
// carry none of them, whatever context the relay is ever given.
func (w *OutboxWorker) publish(ctx context.Context, evt repository.OutboxTable) error {
	if evt.Topic != erasure.ConfirmationRoutingKey {
		return w.publisher.Publish(ctx, w.exchangeName, evt.Topic, json.RawMessage(evt.Payload))
	}
	bare, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(ctx, cancel)
	defer func() { stop(); cancel() }()
	return w.publisher.Publish(bare, erasure.ConfirmationExchange, evt.Topic, json.RawMessage(evt.Payload))
}

const (
	// batchSize is how many events one poll claims.
	batchSize = 10
	// batchTimeout bounds one claimed batch (the transaction holding the row locks). The
	// transaction is detached from the worker's context so a shutdown right after a successful
	// publish can still record it; a batch is at most batchSize publishes, each bounded by the
	// publisher's confirm wait.
	batchTimeout = 2 * time.Minute
)

// processEvents claims up to batchSize PENDING events (oldest first) with FOR UPDATE SKIP LOCKED
// inside a transaction, publishes them and marks each published one PUBLISHED in that same
// transaction. The row locks are held until the commit, so replicas polling the same table take
// disjoint rows and an event is never published by two replicas at once. A failed publish leaves
// the event PENDING for a later poll. If marking fails (which aborts the transaction) or the
// commit fails, every event of the batch stays PENDING and is published again: delivery is
// at-least-once. A cancelled ctx (shutdown) stops the batch before the next event.
func (w *OutboxWorker) processEvents(ctx context.Context) {
	txCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), batchTimeout)
	defer cancel()
	err := w.db.WithContext(txCtx).Transaction(func(tx *gorm.DB) error {
		var events []repository.OutboxTable
		err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("status = ?", domain.OutboxStatusPending).
			Order("created_at ASC").
			Limit(batchSize).
			Find(&events).Error
		if err != nil {
			return err
		}

		for _, evt := range events {
			if ctx.Err() != nil {
				return nil
			}
			if err := w.publish(ctx, evt); err != nil {
				slog.Error("Failed to publish event", "id", evt.ID, "error", err)
				continue
			}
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
