package postgres

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/party-management/internal/domain"
)

type OutboxWorker struct {
	repo            *OutboxRepository
	rabbitPublisher rabbitmq.Publisher
	batchSize       int
	pollInterval    time.Duration
}

func NewOutboxWorker(repo *OutboxRepository, rabbitPublisher rabbitmq.Publisher) *OutboxWorker {
	return &OutboxWorker{
		repo:            repo,
		rabbitPublisher: rabbitPublisher,
		batchSize:       50,
		pollInterval:    500 * time.Millisecond,
	}
}

func (w *OutboxWorker) Start(ctx context.Context) {
	slog.Info("Starting Outbox Worker...")
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			slog.Info("Stopping Outbox Worker...")
			return
		case <-ticker.C:
			w.processBatch(ctx)
		}
	}
}

// processBatch relays one batch through OutboxRepository.Relay, which claims the rows with
// FOR UPDATE SKIP LOCKED and holds the locks until each published row is marked, so two workers
// never publish the same row at once.
func (w *OutboxWorker) processBatch(ctx context.Context) {
	if err := w.repo.Relay(ctx, w.batchSize, w.processEvent); err != nil {
		slog.Error("Error processing outbox batch", "error", err)
	}
}

// processEvent publishes one claimed event. A nil result lets Relay mark it PUBLISHED; an error
// leaves it PENDING, so the next poll retries it.
func (w *OutboxWorker) processEvent(ctx context.Context, event domain.OutboxEvent) error {
	// Unmarshal wrapper payload to raw json bytes if needed, but it's already json
	var payload any = event.Payload
	exchange := "tmf.events"

	publishCtx := ctx
	// The confirmation of an erase goes to privacy.events, where Customer Management's completion
	// ledger listens (docs/interfaces/customer-erasure.json), and carries no user: it names a service and
	// a customer_ref, never a person, whatever its stored headers hold. It is mandatory: with no queue
	// bound the publish fails and the row stays PENDING, so a lost confirmation is retried, not dropped.
	if event.RoutingKey == erasure.ConfirmationRoutingKey {
		exchange = erasure.ConfirmationExchange
		publishCtx = rabbitmq.WithMandatory(ctx)
	} else if len(event.Headers) > 0 {
		var headers map[string]string
		if err := json.Unmarshal(event.Headers, &headers); err == nil {
			if user, ok := headers["user"]; ok {
				publishCtx = context.WithValue(publishCtx, rabbitmq.ContextKeyUser, user)
			}
			// A stored Authorization (a row from before GAP-012) is deliberately not replayed.
		} else {
			slog.Warn("Failed to unmarshal headers for event", "id", event.ID, "error", err)
		}
	}

	err := w.rabbitPublisher.Publish(publishCtx, exchange, event.RoutingKey, payload)
	if err != nil {
		slog.Error("Failed to publish outbox event", "id", event.ID, "error", err)
	}
	return err
}
