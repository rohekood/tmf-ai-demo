package handler

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/google/uuid"

	"tmf/pkg/rabbitmq"
	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/core/ports"
)

// OrderExchange is the exchange of the checkout saga: the reserve and release commands arrive on
// it and their answers are published to it (docs/interfaces/inventory.json).
const OrderExchange = "ex.domain.order"

// Replier publishes the answer to a saga command (rabbitmq.Publisher is one).
type Replier interface {
	Publish(ctx context.Context, exchange, routingKey string, body any) error
}

// Checkout handles the checkout saga's inventory commands. The reserve command is a capacity
// check (docs/ARCHITECTURE.md section 10): the verdict is a pure function of the pools, so a
// redelivery answers again and the saga ignores an answer it no longer waits for. The release
// command holds nothing to release and is only confirmed.
type Checkout struct {
	capacity ports.CheckoutCapacity
	reply    Replier
}

// NewCheckout returns the saga command handlers.
func NewCheckout(capacity ports.CheckoutCapacity, reply Replier) *Checkout {
	return &Checkout{capacity: capacity, reply: reply}
}

// sagaCommand is the part of cmd.inventory.resource.reserve and .release this service reads.
type sagaCommand struct {
	SagaID string `json:"sagaId"`
}

// parse reads the saga id. A payload that is not JSON or names no saga uuid can never be
// answered, so it is dead-lettered (rabbitmq.Permanent) instead of retried.
func parse(payload []byte) (string, error) {
	var c sagaCommand
	if err := json.Unmarshal(payload, &c); err != nil {
		return "", rabbitmq.Permanent(err)
	}
	// The saga id is echoed exactly as received: the saga matches the answer by it (pocv accepts
	// any form uuid.Parse does, so this does too).
	if _, err := uuid.Parse(c.SagaID); err != nil {
		return "", rabbitmq.Permanent(domain.ErrInvalidRequest)
	}
	return c.SagaID, nil
}

// HandleReserve answers cmd.inventory.resource.reserve with evt.inventory.resource.reserved
// {orderId: sagaId} when every pool of the checkout plan has a free resource, otherwise with
// evt.inventory.resource.failed {orderId, reason, resourceSpecifications}. A pool read or a
// publish that fails is returned, so the command is retried (the saga's own timeout covers a
// command that is never answered).
func (c *Checkout) HandleReserve(ctx context.Context, payload []byte) error {
	sagaID, err := parse(payload)
	if err != nil {
		return err
	}
	verdict, err := c.capacity.CheckCapacity(ctx)
	if err != nil {
		return err
	}
	if verdict.Granted() {
		return c.reply.Publish(ctx, OrderExchange, rabbitmq.EvtInventoryResourceReserved,
			map[string]any{"orderId": sagaID})
	}
	slog.WarnContext(ctx, "checkout refused: no free resource", "sagaId", sagaID, "resourceSpecifications", verdict.Short)
	return c.reply.Publish(ctx, OrderExchange, rabbitmq.EvtInventoryResourceFailed, map[string]any{
		"orderId":                sagaID,
		"reason":                 domain.ReasonInsufficientCapacity,
		"resourceSpecifications": verdict.Short,
	})
}

// HandleRelease answers cmd.inventory.resource.release with evt.inventory.resource.released
// {sagaId}. The check holds nothing, so there is nothing to give back, and a repeated or unknown
// release is confirmed the same way (the saga's contract requires it).
func (c *Checkout) HandleRelease(ctx context.Context, payload []byte) error {
	sagaID, err := parse(payload)
	if err != nil {
		return err
	}
	return c.reply.Publish(ctx, OrderExchange, rabbitmq.EvtInventoryResourceReleased,
		map[string]any{"sagaId": sagaID})
}
