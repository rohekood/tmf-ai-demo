package rabbitmq

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// DebugMessage represents a captured RabbitMQ message for the UI
type DebugMessage struct {
	ID            string         `json:"id"` // Unique ID for UI tracking
	Timestamp     time.Time      `json:"timestamp"`
	Type          string         `json:"type"` // cmd, evt, query
	Topic         string         `json:"topic"`
	Exchange      string         `json:"exchange,omitempty"`
	CorrelationID string         `json:"correlationId,omitempty"`
	ReplyTo       string         `json:"replyTo,omitempty"`
	Payload       map[string]any `json:"payload"`
	Headers       map[string]any `json:"headers,omitempty"`
	Service       string         `json:"service"` // derived from topic prefix
}

// Broadcaster interface for decoupling from HTTP package
type Broadcaster interface {
	Broadcast(msg any)
}

// debugChannel is the part of an AMQP channel the debug consumer uses. It lets
// tests inject the broker failures a healthy broker never produces.
type debugChannel interface {
	QueueDeclare(name string, durable, autoDelete, exclusive, noWait bool, args amqp.Table) (amqp.Queue, error)
	QueueBind(name, key, exchange string, noWait bool, args amqp.Table) error
	Consume(queue, consumer string, autoAck, exclusive, noLocal, noWait bool, args amqp.Table) (<-chan amqp.Delivery, error)
	Close() error
}

// DebugConsumer consumes all messages for debugging purposes
//
// It subscribes once: StartSubscribing opens one AMQP channel, and Stop (or the
// broker dropping the delivery channel) ends the consume loop and closes that
// channel exactly once. The BFF has no broker reconnect anywhere (its RPC client
// and event consumer do not reconnect either), so a broker drop ends the debug
// stream rather than resubscribing on a dead connection.
type DebugConsumer struct {
	broadcaster Broadcaster
	openChannel func() (debugChannel, error)

	mu        sync.Mutex
	ch        debugChannel
	stop      chan struct{}
	stopped   bool
	closeOnce sync.Once
}

func NewDebugConsumer(client *Client, broadcaster Broadcaster) *DebugConsumer {
	return &DebugConsumer{
		broadcaster: broadcaster,
		openChannel: func() (debugChannel, error) {
			ch, err := client.Connection().Channel()
			if err != nil {
				return nil, err
			}
			return ch, nil
		},
	}
}

// debugExchanges is the list of exchanges the debug consumer binds to.
// Defined at package level so tests can assert the complete set without a live broker.
var debugExchanges = []string{
	"tmf.party",
	"tmf.customer",
	"ex.domain.market",   // Qualification service
	"ex.domain.commerce", // Shopping Cart service
	"ex.domain.order",    // POCV saga service
}

// StartSubscribing sets up a queue to listen to everything on the topic exchange.
// It may be called once, and not after Stop.
func (dc *DebugConsumer) StartSubscribing(exchangeName string) error {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	if dc.stopped {
		return errors.New("debug consumer stopped")
	}
	if dc.ch != nil {
		return errors.New("debug consumer already subscribed")
	}

	ch, err := dc.openChannel()
	if err != nil {
		return fmt.Errorf("failed updates channel: %w", err)
	}
	// Every failure below must release the channel it opened.
	fail := func(err error) error {
		_ = ch.Close()
		return err
	}

	// Declare a temporary exclusive queue for debugging
	q, err := ch.QueueDeclare(
		"",    // name - generated
		false, // durable
		true,  // delete when unused
		true,  // exclusive
		false, // no-wait
		nil,   // arguments
	)
	if err != nil {
		return fail(fmt.Errorf("failed declare debug queue: %w", err))
	}

	// Bind to all topics
	exchanges := debugExchanges

	for _, exchange := range exchanges {
		err = ch.QueueBind(
			q.Name,
			"#",      // routing key - listen to everything
			exchange, // exchange
			false,
			nil,
		)
		if err != nil {
			return fail(fmt.Errorf("failed to bind debug queue to %s: %w", exchange, err))
		}
	}

	msgs, err := ch.Consume(
		q.Name, // queue
		"",     // consumer
		true,   // auto-ack
		false,  // exclusive
		false,  // no-local
		false,  // no-wait
		nil,    // args
	)
	if err != nil {
		return fail(fmt.Errorf("failed register debug consumer: %w", err))
	}

	dc.ch = ch
	dc.stop = make(chan struct{})
	go func(stop <-chan struct{}) {
		dc.handleMessages(stop, msgs)
		dc.closeChannel(ch)
	}(dc.stop)

	return nil
}

// Stop ends the consume loop and closes the AMQP channel. It is idempotent and
// safe to call before StartSubscribing (which then refuses to start).
func (dc *DebugConsumer) Stop() {
	dc.mu.Lock()
	ch := dc.ch
	if !dc.stopped {
		dc.stopped = true
		if dc.stop != nil {
			close(dc.stop)
		}
	}
	dc.mu.Unlock()
	dc.closeChannel(ch)
}

// closeChannel closes the channel at most once, whichever of Stop or a broker
// drop gets here first.
func (dc *DebugConsumer) closeChannel(ch debugChannel) {
	if ch == nil {
		return
	}
	dc.closeOnce.Do(func() { _ = ch.Close() })
}

// handleMessages broadcasts deliveries until stop closes or the broker closes
// the delivery channel (connection lost). A nil stop never fires.
func (dc *DebugConsumer) handleMessages(stop <-chan struct{}, msgs <-chan amqp.Delivery) {
	for {
		var d amqp.Delivery
		select {
		case <-stop:
			return
		case delivery, ok := <-msgs:
			if !ok {
				log.Println("debug consumer: delivery channel closed by the broker, debug stream ended")
				return
			}
			d = delivery
		}
		msgType := "unknown"
		if len(d.RoutingKey) > 4 {
			if d.RoutingKey[:3] == "cmd" {
				msgType = "command"
			} else if d.RoutingKey[:3] == "evt" {
				msgType = "event"
			} else if d.RoutingKey[:5] == "query" {
				msgType = "query"
			}
		}

		service := "unknown"
		if len(d.Exchange) > 4 && d.Exchange[:4] == "tmf." {
			service = d.Exchange[4:]
		} else {
			// Map ordering-related exchanges to "ordering"
			orderingExchanges := map[string]string{
				"ex.domain.market":   "ordering",
				"ex.domain.commerce": "ordering",
				"ex.domain.order":    "ordering",
			}
			if mapped, ok := orderingExchanges[d.Exchange]; ok {
				service = mapped
			}
		}

		var payload map[string]any
		_ = json.Unmarshal(d.Body, &payload) // Ignore error, payload might be raw string or empty

		// If payload failed to unmarshal, store as raw string if possible or empty
		if payload == nil {
			payload = map[string]any{
				"raw": string(d.Body),
			}
		}

		debugMsg := DebugMessage{
			ID:            fmt.Sprintf("%s-%d", d.MessageId, time.Now().UnixNano()), // Generate ID if missing
			Timestamp:     time.Now().UTC(),
			Type:          msgType,
			Topic:         d.RoutingKey,
			CorrelationID: d.CorrelationId,
			ReplyTo:       d.ReplyTo,
			Payload:       payload,
			Service:       service,
		}

		dc.broadcaster.Broadcast(debugMsg)
	}
}
