package worker

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"

	"gorm.io/gorm"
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
// becomes DEAD and is never polled again (inspect and replay it by hand).
type OutboxWorker struct {
	db              *gorm.DB
	rabbitPublisher *publisher.RabbitMQPublisher
	batchSize       int
	pollInterval    time.Duration
	maxAttempts     int
	backoff         func(attempts int) time.Duration
}

func NewOutboxWorker(db *gorm.DB, rabbitPublisher *publisher.RabbitMQPublisher) *OutboxWorker {
	return &OutboxWorker{
		db:              db,
		rabbitPublisher: rabbitPublisher,
		batchSize:       10,
		pollInterval:    1 * time.Second, // Could be configurable
		maxAttempts:     maxAttempts,
		backoff:         retryBackoff,
	}
}

func (w *OutboxWorker) Start(ctx context.Context) {
	log.Println("Starting Outbox Worker...")
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Println("Stopping Outbox Worker...")
			return
		case <-ticker.C:
			w.processBatch(ctx)
		}
	}
}

func (w *OutboxWorker) processBatch(ctx context.Context) {
	var events []repository.OutboxEventModel

	// Fetch pending events and failed ones whose retry time has come.
	// Use a transaction to lock rows if specific DB supports SKIP LOCKED,
	// for now simplistic fetch
	err := w.db.WithContext(ctx).
		Where("status = ? OR (status = ? AND (next_attempt_at IS NULL OR next_attempt_at <= ?))",
			repository.StatusPending, repository.StatusFailed, time.Now().UTC()).
		Order("created_at asc").
		Limit(w.batchSize).
		Find(&events).Error

	if err != nil {
		log.Printf("Error processing outbox batch: %v", err)
		return
	}

	if len(events) == 0 {
		return
	}

	for _, event := range events {
		// Shutdown: leave the rest untouched (still PENDING/FAILED) for the next run.
		if ctx.Err() != nil {
			return
		}
		w.processEvent(ctx, &event)
	}
}

func (w *OutboxWorker) processEvent(ctx context.Context, event *repository.OutboxEventModel) {
	publishCtx := ctx
	if len(event.Headers) > 0 {
		var headers map[string]string
		if err := json.Unmarshal(event.Headers, &headers); err == nil {
			if user, ok := headers["user"]; ok {
				publishCtx = context.WithValue(publishCtx, domain.UserContextKey, user)
			}
			if auth, ok := headers["Authorization"]; ok {
				publishCtx = context.WithValue(publishCtx, domain.AuthContextKey, auth)
			}
		} else {
			log.Printf("Failed to unmarshal headers for event %s: %v", event.ID, err)
		}
	}

	err := w.rabbitPublisher.PublishRaw(publishCtx, event.RoutingKey, event.Payload)
	now := time.Now().UTC()

	if err != nil {
		if ctx.Err() != nil {
			// The publish was cut short by shutdown, not rejected: don't burn an attempt.
			log.Printf("Publish of outbox event %s interrupted by shutdown: %v", event.ID, err)
			return
		}
		log.Printf("Failed to publish outbox event %s: %v", event.ID, err)
		event.Attempts++
		if event.Attempts >= w.maxAttempts {
			log.Printf("Outbox event %s is dead after %d attempts", event.ID, event.Attempts)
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
	if err := w.db.WithContext(saveCtx).Save(event).Error; err != nil {
		log.Printf("Failed to update status for outbox event %s: %v", event.ID, err)
	}
}
