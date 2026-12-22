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

const (
	// maxAttempts is how many failed publishes an event gets before it becomes DEAD.
	maxAttempts = 8
	// backoffBase and backoffCap bound the exponential retry delay: 5s, 10s, 20s ... 5m.
	backoffBase = 5 * time.Second
	backoffCap  = 5 * time.Minute
	// deadReportInterval is how often the worker reports DEAD events (see reportDead).
	deadReportInterval = time.Minute
)

// retryBackoff is the delay before attempt number attempts+1 (attempts >= 1 failures so far).
func retryBackoff(attempts int) time.Duration {
	d := backoffBase
	for i := 1; i < attempts; i++ {
		d *= 2
		if d >= backoffCap {
			return backoffCap
		}
	}
	return d
}

// OutboxWorker relays outbox_events rows to the broker. Delivery is at-least-once. A failed
// publish is saved as FAILED with attempts+1 and a next_attempt_at from retryBackoff; FAILED
// rows whose time has come are polled together with PENDING ones, so a broker outage delays
// events instead of losing them. After maxAttempts failures the row becomes DEAD and is never
// polled again; the worker reports the DEAD count periodically at error level (reportDead). A
// failing row is parked by its backoff, so it neither blocks the rows behind it nor is polled
// in a loop. Each batch is claimed in a transaction with FOR UPDATE SKIP LOCKED (see
// processBatch), so replicas never publish one row at the same time. Same semantics as the
// catalog worker.
type OutboxWorker struct {
	db           *gorm.DB
	tm           *repository.GormTransactionManager
	publisher    rabbitmq.Publisher
	exchangeName string

	maxAttempts        int
	backoff            func(attempts int) time.Duration
	deadReportInterval time.Duration
}

func NewOutboxWorker(db *gorm.DB, pub rabbitmq.Publisher, exchangeName string) *OutboxWorker {
	return &OutboxWorker{
		db:                 db,
		tm:                 repository.NewTransactionManager(db),
		publisher:          pub,
		exchangeName:       exchangeName,
		maxAttempts:        maxAttempts,
		backoff:            retryBackoff,
		deadReportInterval: deadReportInterval,
	}
}

func (w *OutboxWorker) Start(ctx context.Context) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	deadTicker := time.NewTicker(w.deadReportInterval)
	defer deadTicker.Stop()

	w.reportDead(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.processBatch(ctx)
		case <-deadTicker.C:
			w.reportDead(ctx)
		}
	}
}

// reportDead logs the number of DEAD events at error level (key=value fields, so a log-based
// alert can match "outbox has DEAD events" and read dead_count). It stays silent while there are
// none. DEAD events are never retried by the worker, so without this nothing would show them.
func (w *OutboxWorker) reportDead(ctx context.Context) {
	var n int64
	err := w.db.WithContext(ctx).Model(&repository.OutboxEventModel{}).
		Where("status = ?", repository.StatusDead).Count(&n).Error
	if err != nil {
		slog.Error("POCV: error counting DEAD outbox events", "error", err)
		return
	}
	if n > 0 {
		slog.Error("POCV: outbox has DEAD events", "dead_count", n, "table", "outbox_events")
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

// processBatch claims up to batchSize due events (oldest first: PENDING, or FAILED once
// next_attempt_at has passed) with FOR UPDATE SKIP LOCKED inside a transaction, publishes them
// and saves each result in that same transaction. The row locks are held until the status is
// committed, so replicas polling the same table take disjoint rows and an event is never
// published by two replicas at once. If the transaction cannot commit the events stay
// PENDING/FAILED and are published again: delivery is at-least-once.
//
// On shutdown (ctx cancelled) the batch stops before the next event and commits what was already
// saved: the unpublished rows keep their status, so the next worker run claims them. Publishing
// them with the cancelled ctx would fail and burn a retry attempt for each.
func (w *OutboxWorker) processBatch(ctx context.Context) {
	txCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), batchTimeout)
	defer cancel()
	// The relay acts for the service, not for the users whose events it publishes.
	err := w.tm.RunAs(txCtx, repository.SystemUser, func(tctx context.Context) error {
		tx := repository.GetTx(tctx, w.db)
		var events []repository.OutboxEventModel
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("status = ? OR (status = ? AND (next_attempt_at IS NULL OR next_attempt_at <= ?))",
				repository.StatusPending, repository.StatusFailed, time.Now().UTC()).
			Order("created_at ASC").
			Limit(batchSize).
			Find(&events).Error; err != nil {
			return err
		}
		for i := range events {
			if ctx.Err() != nil {
				return nil
			}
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
// saved as FAILED with a retry time, or DEAD once maxAttempts is reached; a publish cut short by
// shutdown is not saved at all (the row stays claimable and no attempt is burnt). An error is
// returned only when the save fails.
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
		if ctx.Err() != nil {
			slog.Warn("POCV: publish of outbox event interrupted by shutdown", "event_id", evt.ID, "error", err)
			return nil
		}
		slog.Error("POCV: failed to publish outbox event", "event_id", evt.ID, "error", err)
		evt.Attempts++
		if evt.Attempts >= w.maxAttempts {
			slog.Error("POCV: outbox event is dead", "event_id", evt.ID, "attempts", evt.Attempts)
			evt.Status = repository.StatusDead
			evt.NextAttemptAt = nil
		} else {
			next := now.Add(w.backoff(evt.Attempts))
			evt.Status = repository.StatusFailed
			evt.NextAttemptAt = &next
		}
	} else {
		evt.Status = repository.StatusPublished
		evt.ProcessedAt = &now
		evt.NextAttemptAt = nil
	}
	return tx.Save(evt).Error
}
