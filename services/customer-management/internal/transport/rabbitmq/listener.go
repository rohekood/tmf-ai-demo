package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Listener manages the RabbitMQ connection and message dispatching
type Listener struct {
	conn *amqp.Connection
}

func NewListener(conn *amqp.Connection) (*Listener, error) {
	return &Listener{conn: conn}, nil
}

func (l *Listener) GetHandler(routingKey string, h *Handlers) (func(context.Context, amqp.Delivery) error, bool) {
	switch routingKey {
	case "cmd.customer.onboard":
		return h.HandleOnboardCustomer, true
	case "cmd.customer.update":
		return h.HandleUpdateCustomer, true
	case "query.customer.get":
		return h.HandleGetCustomer, true
	case "query.customer.search":
		return h.HandleSearchCustomer, true
	case "cmd.customer.delete":
		return h.HandleDeleteCustomer, true
	case CmdCustomerLogInteraction:
		return h.HandleLogInteraction, true
	default:
		return nil, false
	}
}

func (l *Listener) Start(ctx context.Context, h *Handlers) error {
	ch, err := l.conn.Channel()
	if err != nil {
		return fmt.Errorf("failed to open channel: %w", err)
	}
	defer func() { _ = ch.Close() }()

	_, err = ch.QueueDeclarePassive(DeadLetterQueue, true, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("failed to declare DLQ: %w", err)
	}

	err = ch.QueueBind(DeadLetterQueue, "", DeadLetterExchange, false, nil)
	if err != nil {
		return fmt.Errorf("failed to bind DLQ to DLX: %w", err)
	}

	q, err := ch.QueueDeclarePassive(CustomerQueue, true, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("failed to declare queue: %w", err)
	}

	routingKeys := []string{
		"cmd.customer.onboard",
		"cmd.customer.update",
		"cmd.customer.patch",
		// query.customer.get serves the BFF's full-customer fetch on the command
		// exchange (tmf.customer). The RPCHandler on customer_rpc_queue handles the
		// same routing key on a different exchange (customer.events) for the
		// pricing-summary RPC used by qualification/cart/pocv — the two coexist.
		"query.customer.get",
		"query.customer.search",
		"cmd.customer.delete",
		CmdCustomerLogInteraction,
	}

	for _, rk := range routingKeys {
		err = ch.QueueBind(q.Name, rk, CommandExchange, false, nil)
		if err != nil {
			return fmt.Errorf("failed to bind command queue: %w", err)
		}
	}

	eq, err := ch.QueueDeclarePassive(EventQueue, true, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("failed to declare event queue: %w", err)
	}

	eventRoutingKeys := []string{
		"evt.party.updated",
		"evt.party.deleted",
		"evt.party.deletion_initiated",
	}

	for _, rk := range eventRoutingKeys {
		err = ch.QueueBind(eq.Name, rk, EventExchange, false, nil)
		if err != nil {
			return fmt.Errorf("failed to bind event queue: %w", err)
		}
	}

	msgs, err := ch.Consume(
		q.Name,
		"",
		false, // auto-ack
		false,
		false,
		false,
		nil,
	)
	if err != nil {
		return fmt.Errorf("failed to consume commands: %w", err)
	}

	eventMsgs, err := ch.Consume(
		eq.Name,
		"",
		false,
		false,
		false,
		false,
		nil,
	)
	if err != nil {
		return fmt.Errorf("failed to consume events: %w", err)
	}

	slog.Info("Customer Management listener started...")

	// Launch event consumer
	go func() {
		wrappedHandler := partyEventHandler(h)

		for d := range eventMsgs {
			settle(d, wrappedHandler(ctx, d), "event")
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case d, ok := <-msgs:
			if !ok {
				// The broker closed the channel (connection lost): a closed channel would
				// otherwise yield empty deliveries forever.
				return errors.New("command delivery channel closed")
			}
			go l.dispatch(ctx, h, d)
		}
	}
}

// partyEventHandler wraps the party event handler with its middlewares. Unlike commands, events do
// not require an Authorization header: the party outbox does not store the originating user's
// bearer token (GAP-012), so an event carries the user's identity (the "user" header) only.
func partyEventHandler(h *Handlers) func(ctx context.Context, d amqp.Delivery) error {
	return Chain(h.HandlePartyEvent,
		// TracingMiddleware("customer-management"),
		AuthMiddleware())
}

// dispatch routes one command delivery to its handler, replies with the error if the
// handler fails and the sender asked for a reply, then acks or nacks the message.
func (l *Listener) dispatch(ctx context.Context, h *Handlers, d amqp.Delivery) {
	targetHandler, valid := l.GetHandler(d.RoutingKey, h)
	if !valid {
		slog.Warn("unknown routing key", "routing_key", d.RoutingKey)
		if nackErr := d.Nack(false, false); nackErr != nil {
			slog.Error("failed to nack message", "error", nackErr)
		}
		return
	}

	// Wrap with middlewares
	wrappedHandler := Chain(targetHandler,
		// TracingMiddleware("customer-management"),
		AuthMiddleware(),
		JWTMiddleware())

	err := wrappedHandler(ctx, d)
	if err != nil && d.ReplyTo != "" {
		l.replyError(ctx, d, err)
	}
	settle(d, err, "message")
}

// replyError publishes the safe error envelope {"error", "code"} to the delivery's reply queue.
func (l *Listener) replyError(ctx context.Context, d amqp.Delivery, handlerErr error) {
	errBody, _ := json.Marshal(errorReply(handlerErr))

	ch, err := l.conn.Channel()
	if err != nil {
		slog.Error("failed to open channel to send error reply", "error", err)
		return
	}
	defer func() { _ = ch.Close() }()
	if err := ch.PublishWithContext(ctx,
		"",        // exchange
		d.ReplyTo, // routing key
		false,     // mandatory
		false,     // immediate
		amqp.Publishing{
			ContentType:   "application/json",
			CorrelationId: d.CorrelationId,
			Body:          errBody,
		}); err != nil {
		slog.Error("failed to publish error reply", "error", err)
	}
}

// settle acks a handled delivery, or nacks it without requeue (sending it to the DLX)
// when the handler failed.
func settle(d amqp.Delivery, handlerErr error, kind string) {
	if handlerErr != nil {
		slog.Error("error handling "+kind, "routing_key", d.RoutingKey, "error", handlerErr)
		if nackErr := d.Nack(false, false); nackErr != nil {
			slog.Error("failed to nack message", "error", nackErr)
		}
		return
	}
	if ackErr := d.Ack(false); ackErr != nil {
		slog.Error("failed to ack message", "error", ackErr)
	}
}
