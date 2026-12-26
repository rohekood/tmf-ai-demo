package handler

import (
	"context"
	"encoding/json"
	"errors"

	"tmf/pkg/rabbitmq"
	"tmf/services/resource-allocation/internal/core/ports"
)

// MarketExchange is the exchange qualification's capacity query arrives on.
const MarketExchange = "ex.domain.market"

// errNoReplyAddress marks a query that carries no reply-to or correlation id: nobody waits for
// the answer, so it is dead-lettered instead of retried.
var errNoReplyAddress = errors.New("capacity query has no reply-to or correlation id")

// QueueReplier publishes the answer of an RPC to the caller's reply queue (rabbitmq.Publisher is one).
type QueueReplier interface {
	PublishToQueue(ctx context.Context, queueName string, correlationID string, body any) error
}

// Capacity handles query.inventory.resource.capacity (docs/interfaces/inventory.json): the free
// resources of a resource type, read from the pools. The answer is a pure read, so a redelivery
// answers again.
type Capacity struct {
	pools ports.PoolCapacity
	reply QueueReplier
}

// NewCapacity returns the capacity query handler.
func NewCapacity(pools ports.PoolCapacity, reply QueueReplier) *Capacity {
	return &Capacity{pools: pools, reply: reply}
}

// capacityQuery is the part of the request this service reads. locationId is accepted and
// ignored: the pools have no location (docs/ARCHITECTURE.md section 11).
type capacityQuery struct {
	ResourceType string `json:"resourceType"`
}

// HandleCapacity answers the query with {total, used, reserved, free} on the caller's reply
// queue. A pool read or a publish that fails is returned, so the query is retried (the caller's
// own RPC timeout covers one that is never answered).
func (c *Capacity) HandleCapacity(ctx context.Context, payload []byte) error {
	replyTo, _ := ctx.Value(rabbitmq.ContextKeyReplyTo).(string)
	correlationID, _ := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID).(string)
	if replyTo == "" || correlationID == "" {
		return rabbitmq.Permanent(errNoReplyAddress)
	}
	var q capacityQuery
	if err := json.Unmarshal(payload, &q); err != nil {
		return err // a JSON decoding error is permanent for the consumer (rabbitmq.IsPermanent)
	}
	capacity, err := c.pools.PoolCapacity(ctx, q.ResourceType)
	if err != nil {
		return err
	}
	return c.reply.PublishToQueue(ctx, replyTo, correlationID, capacity)
}
