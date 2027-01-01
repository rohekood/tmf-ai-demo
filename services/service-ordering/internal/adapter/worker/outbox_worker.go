// Package worker relays the transactional outbox to the broker.
package worker

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/adapter/repository"
)

const (
	// maxAttempts is how many failed publishes an event gets before it becomes DEAD.
	maxAttempts = 8
	// backoffBase and backoffCap bound the exponential retry delay: 5s, 10s, 20s ... 5m.
	backoffBase = 5 * time.Second
	backoffCap  = 5 * time.Minute
	// saveTimeout bounds the save of an event's outcome, detached from the worker's context so a
	// shutdown right after a successful publish cannot lose the status (and cause a duplicate
	// publish on restart).
	saveTimeout = 3 * time.Second
	// batchTimeout bounds one claimed batch (the transaction holding the row locks), detached from
	// the worker's context for the same reason. A batch is at most batchSize events, each bounded
	// by the publisher's confirm timeout. Publishing outside the claiming transaction would release
	// the SKIP LOCKED row locks that keep replicas from publishing one event at once.
	batchTimeout = 2 * time.Minute
	// batchSize is how many events one poll claims.
	batchSize = 10
	// deadReportInterval is how often the worker reports DEAD events (see reportDead).
	deadReportInterval = time.Minute
)

// relayedHeaders are the only stored header keys the relay re-attaches to a message (GAP-012):
// the identity and the trace. Any other stored key, an Authorization in particular, is not replayed.
var relayedHeaders = []string{rabbitmq.HeaderUserID, rabbitmq.HeaderCorrelationID}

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

// OutboxWorker relays outbox_events rows to the broker. Delivery is at-least-once, so consumers
// must be idempotent. A failed publish is saved as FAILED with attempts+1 and a next_attempt_at
// from retryBackoff; FAILED events whose time has come are polled together with PENDING ones.
// After maxAttempts failures the event becomes DEAD and is never polled again: the worker reports
// the DEAD count periodically at error level (reportDead).
//
// Each batch is claimed in a transaction with FOR UPDATE SKIP LOCKED, so replicas polling the same
// table take disjoint rows and an event is never published by two replicas at once.
type OutboxWorker struct {
	db           *gorm.DB
	publisher    rabbitmq.Publisher
	exchange     string
	routes       []route
	pollInterval time.Duration
	maxAttempts  int
	backoff      func(attempts int) time.Duration

	deadReportInterval time.Duration
}

// NewOutboxWorker returns a relay that publishes to exchange through pub.
func NewOutboxWorker(db *gorm.DB, pub rabbitmq.Publisher, exchange string) *OutboxWorker {
	return &OutboxWorker{
		db: db, publisher: pub, exchange: exchange,
		pollInterval: time.Second, maxAttempts: maxAttempts, backoff: retryBackoff,
		deadReportInterval: deadReportInterval,
	}
}

// route sends the events whose routing key starts with prefix to another exchange.
type route struct{ prefix, exchange string }

// WithRoute publishes the events whose routing key starts with prefix to exchange instead of the
// worker's own, mandatory: a command that no queue is bound for fails and is retried with the
// outbox's backoff, instead of being dropped by the broker, so it is still there once the
// receiving service's queue exists. It returns w.
func (w *OutboxWorker) WithRoute(prefix, exchange string) *OutboxWorker {
	w.routes = append(w.routes, route{prefix, exchange})
	return w
}

// destination is the exchange an event is published to and whether the publish is mandatory.
func (w *OutboxWorker) destination(routingKey string) (exchange string, mandatory bool) {
	// The confirmation of an erase goes to privacy.events, where Customer Management's completion
	// ledger listens (docs/interfaces/customer-erasure.json).
	if routingKey == erasure.ConfirmationRoutingKey {
		return erasure.ConfirmationExchange, false
	}
	for _, r := range w.routes {
		if strings.HasPrefix(routingKey, r.prefix) {
			return r.exchange, true
		}
	}
	return w.exchange, false
}

// Start polls until ctx is cancelled.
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

// reportDead logs the number of DEAD events at error level (key=value fields, so a log-based alert
// can match "outbox has DEAD events" and read dead_count). It stays silent while there are none.
// DEAD events are never retried by the worker, so without this nothing would show them.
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
// passed) oldest first with FOR UPDATE SKIP LOCKED inside a transaction, publishes them and saves
// each result in that same transaction. The transaction is detached from ctx so a shutdown after a
// successful publish can still record it; only the fetch and the publishes observe ctx. If the
// transaction cannot commit, the events stay PENDING/FAILED and are published again.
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

	var events []repository.OutboxEventModel
	err := tx.WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
		Where("status = ? OR (status = ? AND (next_attempt_at IS NULL OR next_attempt_at <= ?))",
			repository.StatusPending, repository.StatusFailed, time.Now().UTC()).
		Order("created_at asc").
		Limit(batchSize).
		Find(&events).Error
	if err != nil {
		slog.Error("error processing outbox batch", "error", err)
		return
	}

	for i := range events {
		// Shutdown: leave the rest untouched (still PENDING/FAILED) for the next run.
		if ctx.Err() != nil {
			return
		}
		if !w.processEvent(ctx, tx, &events[i]) {
			return // the transaction is unusable after a failed save; the rest is retried
		}
	}
}

// publishContext returns ctx carrying the allow-listed stored headers under the keys the
// publisher reads. Unparseable or empty headers leave ctx unchanged.
func publishContext(ctx context.Context, event *repository.OutboxEventModel) context.Context {
	var headers map[string]string
	if len(event.Headers) == 0 {
		return ctx
	}
	if err := json.Unmarshal(event.Headers, &headers); err != nil {
		slog.Warn("failed to unmarshal outbox event headers", "event_id", event.ID, "error", err)
		return ctx
	}
	for _, k := range relayedHeaders {
		if v, ok := headers[k]; ok {
			ctx = context.WithValue(ctx, rabbitmq.Key(k), v)
		}
	}
	return ctx
}

// processEvent publishes one claimed event and saves its outcome in tx. It reports false when the
// batch must stop (shutdown during the publish, or the save failed).
func (w *OutboxWorker) processEvent(ctx context.Context, tx *gorm.DB, event *repository.OutboxEventModel) bool {
	pubCtx := publishContext(ctx, event)
	exchange, mandatory := w.destination(event.RoutingKey)
	if mandatory {
		pubCtx = rabbitmq.WithMandatory(pubCtx)
	}
	err := w.publisher.Publish(pubCtx, exchange, event.RoutingKey, json.RawMessage(event.Payload))
	now := time.Now().UTC()

	if err != nil {
		if ctx.Err() != nil {
			// The publish was cut short by shutdown, not rejected: don't burn an attempt.
			slog.Warn("publish of outbox event interrupted by shutdown", "event_id", event.ID, "error", err)
			return false
		}
		slog.Error("failed to publish outbox event", "event_id", event.ID, "routing_key", event.RoutingKey, "error", err)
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
		slog.Info("published event", "routing_key", event.RoutingKey, "event_id", event.ID)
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

// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many it
// removed; PENDING, FAILED and DEAD rows are never deleted. It makes the worker the store of
// pkg/outbox's Pruner.
func (w *OutboxWorker) PruneOutbox(ctx context.Context, before time.Time) (int64, error) {
	res := w.db.WithContext(ctx).Where("status = ? AND created_at < ?", repository.StatusPublished, before).
		Delete(&repository.OutboxEventModel{})
	return res.RowsAffected, res.Error
}
