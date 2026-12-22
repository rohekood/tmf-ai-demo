package worker

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// maxAttempts is how many failed publishes an event gets before it becomes DEAD.
	maxAttempts = 8
	// backoffBase and backoffCap bound the exponential retry delay: 5s, 10s, 20s ... 5m.
	backoffBase = 5 * time.Second
	backoffCap  = 5 * time.Minute
	// saveTimeout bounds the final status save, which runs detached from the worker's
	// context so a shutdown right after a successful publish cannot lose the status
	// (and cause a duplicate publish on restart).
	saveTimeout = 3 * time.Second
	// batchTimeout bounds one claimed batch (the transaction holding the row locks), detached
	// from the worker's context for the same reason as saveTimeout. A batch is at most
	// batchSize events, each bounded by the publisher's confirm timeout.
	//
	// The window is deliberately kept as is (publish-then-save in short transactions and a lower
	// bound were considered and rejected). A healthy broker confirms in about a millisecond, so a
	// batch of 10 holds its row locks and its one pooled connection for ~10 ms; only a stalled
	// broker stretches that, and it does so at most to the 10 x 5s confirm waits, capped here.
	// Publishing outside the claiming transaction would release the SKIP LOCKED row locks that
	// keep replicas from publishing the same event at once, and a smaller cap would abort a batch
	// the stalled broker is already failing. The cost of the window is one pooled connection per
	// worker (one worker per replica) and locks only on rows that are being relayed anyway.
	batchTimeout = 2 * time.Minute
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

// OutboxWorker relays outbox_events rows to the broker. Delivery is at-least-once:
// consumers are idempotent upserts. A failed publish is saved as FAILED with
// attempts+1 and a next_attempt_at from retryBackoff; FAILED events whose time has
// come are polled together with PENDING ones. After maxAttempts failures the event
// becomes DEAD and is never polled again: the worker reports the DEAD count periodically at
// error level (reportDead); see docs/ARCHITECTURE.md ("Operating the outbox") for how to inspect
// and replay them.
//
// Each batch is claimed in a transaction with FOR UPDATE SKIP LOCKED, so replicas polling the
// same table take disjoint rows and an event is never published by two replicas at once.
type OutboxWorker struct {
	db              *gorm.DB
	rabbitPublisher *publisher.RabbitMQPublisher
	batchSize       int
	pollInterval    time.Duration
	maxAttempts     int
	backoff         func(attempts int) time.Duration

	deadReportInterval time.Duration
}

func NewOutboxWorker(db *gorm.DB, rabbitPublisher *publisher.RabbitMQPublisher) *OutboxWorker {
	return &OutboxWorker{
		db:              db,
		rabbitPublisher: rabbitPublisher,
		batchSize:       10,
		pollInterval:    1 * time.Second, // Could be configurable
		maxAttempts:     maxAttempts,
		backoff:         retryBackoff,

		deadReportInterval: deadReportInterval,
	}
}

func (w *OutboxWorker) Start(ctx context.Context) {
	slog.Info("starting outbox worker")
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()
	deadTicker := time.NewTicker(w.deadReportInterval)
	defer deadTicker.Stop()

	w.reportDead(ctx)
	for {
		select {
		case <-ctx.Done():
			slog.Info("stopping outbox worker")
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
		slog.Error("error counting DEAD outbox events", "error", err)
		return
	}
	if n > 0 {
		slog.Error("outbox has DEAD events", "dead_count", n, "table", "outbox_events")
	}
}

// processBatch claims up to batchSize due events (PENDING, or FAILED once next_attempt_at has
// passed) with FOR UPDATE SKIP LOCKED inside a transaction, publishes them and saves each
// result in that same transaction. The transaction is detached from ctx so a shutdown after a
// successful publish can still record it; only the fetch and the publishes observe ctx. If the
// transaction cannot commit, the events stay PENDING/FAILED and are published again: delivery
// is at-least-once.
func (w *OutboxWorker) processBatch(ctx context.Context) {
	txCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), batchTimeout)
	defer cancel()
	tx := w.db.WithContext(txCtx).Begin()
	if tx.Error != nil {
		slog.Error("error processing outbox batch", "error", tx.Error)
		return
	}
	defer func() {
		if err := tx.Commit().Error; err != nil {
			slog.Error("error committing outbox batch", "error", err)
		}
	}()

	// The relay acts for the service, not for the users whose events it publishes.
	if err := repository.SetAuditUser(tx, repository.SystemUser); err != nil {
		slog.Error("error processing outbox batch", "error", err)
		return
	}

	var events []repository.OutboxEventModel
	err := tx.WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
		Where("status = ? OR (status = ? AND (next_attempt_at IS NULL OR next_attempt_at <= ?))",
			repository.StatusPending, repository.StatusFailed, time.Now().UTC()).
		Order("created_at asc").
		Limit(w.batchSize).
		Find(&events).Error
	if err != nil {
		slog.Error("error processing outbox batch", "error", err)
		return
	}

	for _, event := range events {
		// Shutdown: leave the rest untouched (still PENDING/FAILED) for the next run.
		if ctx.Err() != nil {
			return
		}
		if !w.processEvent(ctx, tx, &event) {
			return // the transaction is unusable after a failed save; the rest is retried
		}
	}
}

// processEvent publishes one claimed event and saves its outcome in tx. It reports false when
// the batch must stop (shutdown during the publish, or the save failed).
func (w *OutboxWorker) processEvent(ctx context.Context, tx *gorm.DB, event *repository.OutboxEventModel) bool {
	publishCtx := ctx
	if len(event.Headers) > 0 {
		var headers map[string]string
		if err := json.Unmarshal(event.Headers, &headers); err == nil {
			if user, ok := headers["user"]; ok {
				publishCtx = context.WithValue(publishCtx, domain.UserContextKey, user)
			}
			// A stored Authorization (a row from before GAP-012) is deliberately not replayed.
		} else {
			slog.Warn("failed to unmarshal outbox event headers", "event_id", event.ID, "error", err)
		}
	}

	err := w.rabbitPublisher.PublishRaw(publishCtx, event.RoutingKey, event.Payload)
	now := time.Now().UTC()

	if err != nil {
		if ctx.Err() != nil {
			// The publish was cut short by shutdown, not rejected: don't burn an attempt.
			slog.Warn("publish of outbox event interrupted by shutdown", "event_id", event.ID, "error", err)
			return false
		}
		slog.Error("failed to publish outbox event", "event_id", event.ID, "error", err)
		event.Attempts++
		if event.Attempts >= w.maxAttempts {
			slog.Error("outbox event is dead", "event_id", event.ID, "attempts", event.Attempts)
			event.Status = repository.StatusDead
			event.NextAttemptAt = nil
		} else {
			next := now.Add(w.backoff(event.Attempts))
			event.Status = repository.StatusFailed
			event.NextAttemptAt = &next
		}
	} else {
		event.Status = repository.StatusPublished
		event.ProcessedAt = &now
		event.NextAttemptAt = nil
	}

	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	if err := tx.WithContext(saveCtx).Save(event).Error; err != nil {
		slog.Error("failed to update status for outbox event", "event_id", event.ID, "error", err)
		return false
	}
	return true
}
