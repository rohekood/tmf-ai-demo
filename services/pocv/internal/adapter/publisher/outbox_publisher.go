package publisher

import (
	"context"
	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/adapter/repository"
	"tmf/services/pocv/internal/core/domain"

	"gorm.io/gorm"
)

type OutboxPublisher struct {
	db *gorm.DB
}

func NewOutboxPublisher(db *gorm.DB) *OutboxPublisher {
	return &OutboxPublisher{db: db}
}

func (p *OutboxPublisher) getDB(ctx context.Context) *gorm.DB {
	tx, ok := repository.DBFromContext(ctx)
	if ok {
		return tx
	}
	return p.db.WithContext(ctx)
}

func (p *OutboxPublisher) saveEvent(ctx context.Context, routingKey string, payload any) error {
	// Add standard headers from the context. rabbitmq.Key(rabbitmq.HeaderUser) is the same
	// key as rabbitmq.ContextKeyUser, so one lookup covers both spellings.
	headers := make(map[string]string)
	if user, ok := ctx.Value(rabbitmq.ContextKeyUser).(string); ok {
		headers["user"] = user
	}
	// The consumer stores a received X-User-ID under ContextKeyUserID; persist it so the
	// relayed event carries the originating user to the BFF /ws/events hub.
	if uid, ok := ctx.Value(rabbitmq.ContextKeyUserID).(string); ok && uid != "" {
		headers[rabbitmq.HeaderUserID] = uid
	}
	if auth, ok := ctx.Value(rabbitmq.Key(rabbitmq.HeaderAuthorization)).(string); ok {
		headers["Authorization"] = auth
	}

	evt, err := repository.NewOutboxEvent(routingKey, payload, headers)
	if err != nil {
		return err
	}
	return p.getDB(ctx).Create(evt).Error
}

func (p *OutboxPublisher) PublishOrderCreated(ctx context.Context, evt domain.OrderCreatedEvent) error {
	return p.saveEvent(ctx, "evt.order.created", evt)
}

func (p *OutboxPublisher) PublishReserveInventory(ctx context.Context, cmd domain.ReserveInventoryCommand) error {
	return p.saveEvent(ctx, "cmd.inventory.reserve", cmd)
}

func (p *OutboxPublisher) PublishOrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error {
	return p.saveEvent(ctx, "evt.order.completed", evt)
}

func (p *OutboxPublisher) PublishOrderFailed(ctx context.Context, evt domain.OrderFailedEvent) error {
	return p.saveEvent(ctx, "evt.order.failed", evt)
}
