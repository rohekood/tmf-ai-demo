package postgres

import (
	"context"
	"encoding/json"
	"tmf/services/party-management/internal/domain"

	"github.com/google/uuid"
)

type OutboxPublisher struct {
	repo *OutboxRepository
}

func NewOutboxPublisher(repo *OutboxRepository) *OutboxPublisher {
	return &OutboxPublisher{repo: repo}
}

// Publish implements the EventPublisher interface but saves to outbox
func (p *OutboxPublisher) Publish(ctx context.Context, exchange, routingKey string, event any) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}

	// Store the acting user only. The caller's Authorization bearer token is deliberately never
	// persisted: a user JWT at rest in outbox_events could be replayed by anyone with DB access
	// while it is valid (GAP-012).
	headers := make(map[string]string)
	if user, ok := ctx.Value(domain.UserContextKey).(string); ok {
		headers["user"] = user
	}

	// Marshalling a map[string]string cannot fail.
	headerBytes, _ := json.Marshal(headers)

	outboxEvent := &domain.OutboxEvent{
		ID:         uuid.New().String(),
		RoutingKey: routingKey,
		Payload:    payload,
		Headers:    headerBytes,
		Status:     domain.StatusPending,
	}

	return p.repo.Save(ctx, outboxEvent)
}
