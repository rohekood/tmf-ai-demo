package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	pkgrmq "tmf/pkg/rabbitmq"
)

// EventBinding binds the fan-out queue to one exchange with one routing key.
type EventBinding struct {
	Exchange string
	Key      string
}

// EventBindings are the events /ws/events delivers: every catalog event, plus the
// events a user acts on from the domain exchanges (the order saga status, the
// qualification result, and the failure of a cart add the BFF had answered 202 to). The domain exchanges are bound narrowly, not with evt.#:
// every other event carries no X-User-ID and would only be a wasted delivery. They
// match the bindings scripts/rabbitmq/definitions.json gives the shared queue
// q.bff.events (pinned by a test).
var EventBindings = []EventBinding{
	{Exchange: "catalog_events", Key: "evt.#"},
	{Exchange: "ex.domain.order", Key: "evt.order.saga.#"},
	{Exchange: "ex.domain.market", Key: "evt.qual.#"},
	{Exchange: "ex.domain.commerce", Key: "evt.cart.item.add_failed"},
}

// fanoutChannel is the part of an AMQP channel the fan-out consumer uses, so tests
// can inject broker failures a healthy broker never produces.
type fanoutChannel interface {
	ExchangeDeclare(name, kind string, durable, autoDelete, internal, noWait bool, args amqp.Table) error
	ExchangeDeclarePassive(name, kind string, durable, autoDelete, internal, noWait bool, args amqp.Table) error
	QueueDeclare(name string, durable, autoDelete, exclusive, noWait bool, args amqp.Table) (amqp.Queue, error)
	QueueBind(name, key, exchange string, noWait bool, args amqp.Table) error
	Consume(queue, consumer string, autoAck, exclusive, noLocal, noWait bool, args amqp.Table) (<-chan amqp.Delivery, error)
	NotifyClose(c chan *amqp.Error) chan *amqp.Error
	Close() error
}

// FanoutConsumer gives one BFF replica its own copy of every event: it declares an
// exclusive, auto-delete queue with a server-generated name and binds it to
// EventBindings, so each replica receives every event no matter how many run (the
// shared durable queue q.bff.events delivers each event to one replica only).
//
// The queue lives and dies with the replica's connection. Events published while a
// replica is disconnected are not queued for it and are lost to its clients; there
// is no in-process reconnect (the BFF exits and restarts, see cmd/server), so a
// restarted replica starts from a new queue and clients reconnect and refetch.
// Messages are consumed with auto-ack and a handler error drops that event for this
// replica: a websocket push is not worth a retry loop or a dead-letter queue.
// It implements pkg/rabbitmq.Consumer.
type FanoutConsumer struct {
	ch         fanoutChannel
	queue      string
	bindings   []EventBinding
	msgTimeout time.Duration
	onLost     func(error)
	closed     chan *amqp.Error
	reasonWait time.Duration
	done       chan struct{} // closed when the delivery loop ends
	stop       chan struct{}
	stopOnce   sync.Once
	mu         sync.Mutex
	subscribed bool
}

// NewFanoutConsumer opens a channel on conn, declares the exchanges (passively when
// passive is set, as in production where they are provisioned externally) and the
// exclusive queue. msgTimeout bounds each handler call (zero = no deadline). onLost
// is called, once, when the broker drops the delivery channel without Close.
func NewFanoutConsumer(conn *amqp.Connection, bindings []EventBinding, passive bool, msgTimeout time.Duration, onLost func(error)) (*FanoutConsumer, error) {
	ch, err := conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("failed to open channel: %w", err)
	}
	return newFanoutConsumer(ch, bindings, passive, msgTimeout, onLost)
}

func newFanoutConsumer(ch fanoutChannel, bindings []EventBinding, passive bool, msgTimeout time.Duration, onLost func(error)) (*FanoutConsumer, error) {
	for _, b := range bindings {
		var err error
		if passive {
			err = ch.ExchangeDeclarePassive(b.Exchange, "topic", true, false, false, false, nil)
		} else {
			err = ch.ExchangeDeclare(b.Exchange, "topic", true, false, false, false, nil)
		}
		if err != nil {
			_ = ch.Close()
			return nil, fmt.Errorf("failed to declare exchange %s: %w", b.Exchange, err)
		}
	}
	q, err := ch.QueueDeclare("", false, true, true, false, nil) // server-named, auto-delete, exclusive
	if err != nil {
		_ = ch.Close()
		return nil, fmt.Errorf("failed to declare fan-out queue: %w", err)
	}
	return &FanoutConsumer{
		ch:         ch,
		queue:      q.Name,
		bindings:   bindings,
		msgTimeout: msgTimeout,
		onLost:     onLost,
		closed:     ch.NotifyClose(make(chan *amqp.Error, 1)),
		reasonWait: closeReasonWait,
		done:       make(chan struct{}),
		stop:       make(chan struct{}),
	}, nil
}

// Queue is the server-generated queue name.
func (c *FanoutConsumer) Queue() string { return c.queue }

// Subscribe binds the queue to every EventBinding and starts delivering to handler.
// The bindings, not topic, select the events (topic is only for the interface). It
// may be called once.
func (c *FanoutConsumer) Subscribe(topic string, handler pkgrmq.ConsumerHandler) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.subscribed {
		return errors.New("fan-out consumer already subscribed")
	}
	for _, b := range c.bindings {
		if err := c.ch.QueueBind(c.queue, b.Key, b.Exchange, false, nil); err != nil {
			return fmt.Errorf("failed to bind queue to %s: %w", b.Exchange, err)
		}
	}
	msgs, err := c.ch.Consume(c.queue, "", true, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("failed to start consuming: %w", err)
	}
	c.subscribed = true
	slog.Info("events fan-out consumer started", "queue", c.queue, "topic", topic)
	go c.loop(msgs, handler)
	return nil
}

func (c *FanoutConsumer) loop(msgs <-chan amqp.Delivery, handler pkgrmq.ConsumerHandler) {
	defer close(c.done)
	for {
		select {
		case <-c.stop:
			return
		case d, ok := <-msgs:
			if !ok {
				c.lost()
				return
			}
			if err := c.invoke(d, handler); err != nil {
				slog.Warn("events fan-out: handler failed, event dropped", "error", err, "routingKey", d.RoutingKey)
			}
		}
	}
}

// lost reports a delivery channel the broker closed (not Close).
func (c *FanoutConsumer) lost() {
	select {
	case <-c.stop:
		return
	default:
	}
	err := errors.New("events fan-out consumer: delivery channel closed")
	select {
	case reason := <-c.closed:
		if reason != nil {
			err = fmt.Errorf("events fan-out consumer: broker closed the channel: %w", reason)
		}
	case <-time.After(c.reasonWait):
	}
	slog.Error("events fan-out consumer lost", "error", err)
	if c.onLost != nil {
		c.onLost(err)
	}
}

// invoke runs the handler once, with the context values a pkg/rabbitmq consumer
// gives one (user id, correlation id, routing key) that the events hub reads.
func (c *FanoutConsumer) invoke(d amqp.Delivery, handler pkgrmq.ConsumerHandler) error {
	ctx := context.Background()
	var cancel context.CancelFunc
	if c.msgTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, c.msgTimeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	if v, ok := d.Headers[pkgrmq.HeaderCorrelationID].(string); ok {
		ctx = context.WithValue(ctx, pkgrmq.ContextKeyCorrelationID, v)
	}
	if v, ok := d.Headers[pkgrmq.HeaderUserID].(string); ok {
		ctx = context.WithValue(ctx, pkgrmq.ContextKeyUserID, v)
	}
	ctx = context.WithValue(ctx, pkgrmq.ContextKeyRoutingKey, d.RoutingKey)
	return handler(ctx, d.Body)
}

// Close stops delivering and closes the channel; the broker then deletes the
// exclusive queue. It is idempotent.
func (c *FanoutConsumer) Close() error {
	var err error
	c.stopOnce.Do(func() {
		close(c.stop)
		err = c.ch.Close()
		if errors.Is(err, amqp.ErrClosed) {
			err = nil
		}
	})
	return err
}
