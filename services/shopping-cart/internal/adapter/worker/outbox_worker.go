package worker

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/core/domain"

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

func NewOutboxWorker(db *gorm.DB, pub rabbitmq.Publisher, exchangeName string) *OutboxWorker {
	return &OutboxWorker{db: db, publisher: pub, exchangeName: exchangeName}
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

// confirmationContext returns the context the confirmation of an erase is published with: the
// stored correlation id and nothing else. The publisher copies the user keys of its context into the
// message headers, and the confirmation is the one event that must never name or address a person:
// whatever the stored headers hold, only X-Correlation-ID is relayed.
func confirmationContext(ctx context.Context, stored []byte) context.Context {
	var headers map[string]string
	if len(stored) == 0 || json.Unmarshal(stored, &headers) != nil {
		return ctx
	}
	if v, ok := headers[rabbitmq.HeaderCorrelationID]; ok {
		ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderCorrelationID), v)
	}
	return ctx
}

// route returns the exchange a topic is published to and the context to publish it with. Every topic
// goes to the service's own exchange with its stored headers, except the confirmation of an erase
// (docs/interfaces/customer-erasure.json): it goes to privacy.events, where Customer Management's
// completion ledger listens, with the correlation id only.
func (w *OutboxWorker) route(ctx context.Context, evt repository.OutboxTable) (context.Context, string) {
	if evt.Topic == erasure.ConfirmationRoutingKey {
		return confirmationContext(ctx, evt.Headers), erasure.ConfirmationExchange
	}
	return publishContext(ctx, evt.Headers), w.exchangeName
}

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
		// OutboxTable is the persistence model; the domain OutboxEvent carries no GORM tags.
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
			// Publish
			pubCtx, exchange := w.route(ctx, evt)
			if err := w.publisher.Publish(pubCtx, exchange, evt.Topic, json.RawMessage(evt.Payload)); err != nil {
				slog.Error("Failed to publish event", "id", evt.ID, "error", err)
				continue
			}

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
