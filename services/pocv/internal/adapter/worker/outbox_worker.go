package worker

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/adapter/repository"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// OutboxWorker relays PENDING outbox_events rows to the broker. Delivery is at-least-once; a
// failed publish marks the row FAILED, which is not polled again. Each batch is claimed in a
// transaction with FOR UPDATE SKIP LOCKED (see processBatch), so replicas never publish one row
// at the same time.
type OutboxWorker struct {
	db           *gorm.DB
	tm           *repository.GormTransactionManager
	publisher    rabbitmq.Publisher
	exchangeName string
}

func NewOutboxWorker(db *gorm.DB, pub rabbitmq.Publisher, exchangeName string) *OutboxWorker {
	return &OutboxWorker{
		db:           db,
		tm:           repository.NewTransactionManager(db),
		publisher:    pub,
		exchangeName: exchangeName,
	}
}

func (w *OutboxWorker) Start(ctx context.Context) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.processBatch(ctx)
		}
	}
}

// relayedHeaders are the only stored header keys the relay re-attaches (docs/design/01 s.4.2).
var relayedHeaders = []string{rabbitmq.HeaderUser, rabbitmq.HeaderUserID, rabbitmq.HeaderCorrelationID}

// batchTimeout bounds one claimed batch (the transaction holding the row locks). The transaction
// is detached from the worker's context so a shutdown right after a successful publish still
// records it; a batch is at most batchSize events, each bounded by the publisher's confirm wait.
const (
	batchSize    = 10
	batchTimeout = 2 * time.Minute
)

// processBatch claims up to batchSize PENDING events (oldest first) with FOR UPDATE SKIP LOCKED
// inside a transaction, publishes them and saves each result in that same transaction. The row
// locks are held until the status is committed, so replicas polling the same table take disjoint
// rows and an event is never published by two replicas at once. If the transaction cannot commit
// the events stay PENDING and are published again: delivery is at-least-once.
func (w *OutboxWorker) processBatch(ctx context.Context) {
	txCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), batchTimeout)
	defer cancel()
	// The relay acts for the service, not for the users whose events it publishes.
	err := w.tm.RunAs(txCtx, repository.SystemUser, func(tctx context.Context) error {
		tx := repository.GetTx(tctx, w.db)
		var events []repository.OutboxEventModel
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("status = ?", repository.StatusPending).
			Order("created_at ASC").
			Limit(batchSize).
			Find(&events).Error; err != nil {
			return err
		}
		for i := range events {
			if err := w.publishEvent(ctx, tx, &events[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		slog.Error("POCV: error processing outbox batch", "error", err)
	}
}

// publishEvent publishes one claimed event and saves its outcome in tx. A failed publish is
// saved as FAILED (not polled again); an error is returned only when the save fails.
func (w *OutboxWorker) publishEvent(ctx context.Context, tx *gorm.DB, evt *repository.OutboxEventModel) error {
	pubCtx := ctx
	if len(evt.Headers) > 0 {
		var headers map[string]string
		if err := json.Unmarshal(evt.Headers, &headers); err == nil {
			// Only the identity/correlation keys of the GAP-012 contract are re-attached. Any other
			// stored key, in particular an Authorization from a row written before that contract,
			// is deliberately not replayed.
			for _, k := range relayedHeaders {
				if v, ok := headers[k]; ok {
					pubCtx = context.WithValue(pubCtx, rabbitmq.Key(k), v)
				}
			}
		}
	}

	err := w.publisher.Publish(pubCtx, w.exchangeName, evt.Topic, json.RawMessage(evt.Payload))

	now := time.Now().UTC()
	if err != nil {
		slog.Error("POCV: failed to publish outbox event", "event_id", evt.ID, "error", err)
		evt.Status = repository.StatusFailed
	} else {
		evt.Status = repository.StatusPublished
		evt.ProcessedAt = &now
	}
	return tx.Save(evt).Error
}
