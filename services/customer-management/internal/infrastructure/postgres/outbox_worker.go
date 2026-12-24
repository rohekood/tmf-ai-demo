package postgres

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"
	"tmf/pkg/rabbitmq"
	"tmf/services/customer-management/internal/domain"
)

type OutboxWorker struct {
	repo      *OutboxRepository
	publisher rabbitmq.Publisher
	logger    *slog.Logger
	stop      chan struct{}
}

func NewOutboxWorker(repo *OutboxRepository, publisher rabbitmq.Publisher, logger *slog.Logger) *OutboxWorker {
	return &OutboxWorker{
		repo:      repo,
		publisher: publisher,
		logger:    logger,
		stop:      make(chan struct{}),
	}
}

func (w *OutboxWorker) Start(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond) // Poll every 500ms
	defer ticker.Stop()

	w.logger.Info("Starting Outbox Worker")

	for {
		select {
		case <-ctx.Done():
			w.logger.Info("Stopping Outbox Worker via context")
			return
		case <-w.stop:
			w.logger.Info("Stopping Outbox Worker via signal")
			return
		case <-ticker.C:
			w.processEvents(ctx)
		}
	}
}

func (w *OutboxWorker) Stop() {
	close(w.stop)
}

// batchSize is how many events one poll claims.
const batchSize = 10

// EventsExchange is the topic exchange the outbox relay publishes every customer event to
// (evt.customer.created|updated|stateChange|deleted). It is Customer Management's own exchange:
// consumers bind to it directly (account-payment), and scripts/rabbitmq/definitions.json forwards
// evt.customer.# from it to tmf.events, where party-management and pricing bind the same keys.
const EventsExchange = "customer.events"

// processEvents relays one batch through OutboxRepository.Relay, which claims the rows with
// FOR UPDATE SKIP LOCKED and holds the locks until each published row is marked, so two workers
// never publish the same row at once.
func (w *OutboxWorker) processEvents(ctx context.Context) {
	if err := w.repo.Relay(ctx, batchSize, w.publishEvent); err != nil {
		w.logger.Error("Failed to relay outbox events", "error", err)
	}
}

// publishEvent publishes one claimed event. A nil result lets Relay mark it PUBLISHED; an error
// leaves it PENDING, so the next poll retries it.
func (w *OutboxWorker) publishEvent(ctx context.Context, event domain.OutboxEvent) error {
	var payload any
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		w.logger.Error("Failed to unmarshal event payload", "id", event.ID, "error", err)
		return err
	}

	publishCtx := ctx
	if len(event.Headers) > 0 {
		var headers map[string]string
		if err := json.Unmarshal(event.Headers, &headers); err == nil {
			if user, ok := headers["user"]; ok {
				publishCtx = context.WithValue(publishCtx, rabbitmq.ContextKeyUser, user)
			}
			// A stored Authorization (a row from before GAP-012) is deliberately not replayed.
		}
	}

	err := w.publisher.Publish(publishCtx, EventsExchange, event.RoutingKey, payload)
	if err != nil {
		w.logger.Error("Failed to publish event", "id", event.ID, "error", err)
	}
	return err
}
