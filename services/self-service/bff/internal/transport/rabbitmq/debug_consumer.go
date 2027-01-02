package rabbitmq

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/paymenttoken"
)

var (
	paymentTokenKey = []byte(`"paymentMethodToken"`)
	paymentTokenRE  = regexp.MustCompile(`("paymentMethodToken"\s*:\s*)"((?:[^"\\]|\\.)*)"`)
)

// maskPaymentTokens masks the value of every "paymentMethodToken" in a JSON text that goes to the
// debug console, which shows each command and event as it crosses the broker: the token is
// sensitive (it lets whoever holds it ask the provider to charge that method), so only its masked
// form is shown (paymenttoken.Mask). A text without the key is returned as it is, at the cost of
// one byte search. A value with an escape sequence is replaced whole: masking could cut it.
func maskPaymentTokens(body []byte) []byte {
	if !bytes.Contains(body, paymentTokenKey) {
		return body
	}
	return paymentTokenRE.ReplaceAllFunc(body, func(m []byte) []byte {
		g := paymentTokenRE.FindSubmatch(m)
		shown := "***"
		if !strings.Contains(string(g[2]), `\`) {
			shown = paymenttoken.Mask(string(g[2]))
		}
		return append(append([]byte{}, g[1]...), []byte(`"`+shown+`"`)...)
	})
}

// DebugMessage represents a captured RabbitMQ message for the UI
type DebugMessage struct {
	ID            string          `json:"id"` // Unique ID for UI tracking
	Timestamp     time.Time       `json:"timestamp"`
	Type          string          `json:"type"` // cmd, evt, query
	Topic         string          `json:"topic"`
	Exchange      string          `json:"exchange,omitempty"`
	CorrelationID string          `json:"correlationId,omitempty"`
	ReplyTo       string          `json:"replyTo,omitempty"`
	Payload       json.RawMessage `json:"payload"`
	Headers       map[string]any  `json:"headers,omitempty"`
	Service       string          `json:"service"` // derived from topic prefix
}

// Broadcaster interface for decoupling from HTTP package
type Broadcaster interface {
	Broadcast(msg any)
	// Active reports whether anyone would receive a broadcast. Producers check
	// it first and skip building the message when it is false.
	Active() bool
}

// isJSONObject reports whether b is a valid JSON object (a valid document whose
// first non-space byte is '{'), without decoding it.
func isJSONObject(b []byte) bool {
	t := bytes.TrimLeft(b, " \t\r\n")
	return len(t) > 0 && t[0] == '{' && json.Valid(t)
}

// objectPayload returns body as a JSON object payload without decoding it: a
// valid JSON object is carried as is (json.RawMessage), anything else (empty,
// not JSON, or a non-object value) becomes {"raw": "<body as string>"}.
func objectPayload(body []byte) json.RawMessage {
	body = maskPaymentTokens(body)
	if isJSONObject(body) {
		return body
	}
	raw, _ := json.Marshal(map[string]string{"raw": string(body)}) // a string map always encodes
	return raw
}

// requestPayload encodes an RPC request payload once, as raw JSON. A payload that
// is not a JSON object (or cannot be encoded) is wrapped as {"data": <value>}.
func requestPayload(payload any) json.RawMessage {
	data, err := json.Marshal(payload)
	data = maskPaymentTokens(data)
	if err == nil && isJSONObject(data) {
		return data
	}
	if err != nil {
		data = []byte("null")
	}
	return append(append([]byte(`{"data":`), data...), '}')
}

// debugChannel is the part of an AMQP channel the debug consumer uses. It lets
// tests inject the broker failures a healthy broker never produces.
type debugChannel interface {
	QueueDeclare(name string, durable, autoDelete, exclusive, noWait bool, args amqp.Table) (amqp.Queue, error)
	QueueBind(name, key, exchange string, noWait bool, args amqp.Table) error
	Consume(queue, consumer string, autoAck, exclusive, noLocal, noWait bool, args amqp.Table) (<-chan amqp.Delivery, error)
	NotifyClose(c chan *amqp.Error) chan *amqp.Error
	Close() error
}

// closeReasonWait bounds how long a dropped delivery channel waits for the
// NotifyClose reason, which the amqp library delivers just after it closes the
// deliveries. It is a constant: consumers carry their own reasonWait (zero means
// this default) so tests inject a different wait without rewriting shared state.
const closeReasonWait = 2 * time.Second

// DebugConsumer consumes all messages for debugging purposes
//
// It subscribes once: StartSubscribing opens one AMQP channel, and Stop (or the
// broker dropping the delivery channel) ends the consume loop and closes that
// channel exactly once. A broker drop is not retried here: it ends the debug
// stream, is logged at error level with the NotifyClose reason, and is reported
// on Lost so the process can exit and be restarted by the orchestrator.
type DebugConsumer struct {
	broadcaster Broadcaster
	openChannel func() (debugChannel, error)

	mu        sync.Mutex
	ch        debugChannel
	stop      chan struct{}
	stopped   bool
	closeOnce sync.Once
	lost      chan error

	// reasonWait bounds the wait for the NotifyClose reason; zero means
	// closeReasonWait. Only tests set it.
	reasonWait time.Duration
}

// Lost receives one error when the broker drops the debug subscription (not on
// Stop). The channel is never closed.
func (dc *DebugConsumer) Lost() <-chan error {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	return dc.lostLocked()
}

// lostLocked returns the lost channel, creating it on first use; dc.mu is held.
func (dc *DebugConsumer) lostLocked() chan error {
	if dc.lost == nil {
		dc.lost = make(chan error, 1)
	}
	return dc.lost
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

	closed := ch.NotifyClose(make(chan *amqp.Error, 1))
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
	lost := dc.lostLocked()
	go func(stop <-chan struct{}) {
		// A Stop that closed the channel can race the loop's select; that is
		// not a broker drop.
		if err := dc.handleMessages(stop, msgs, closed); err != nil && !dc.isStopped() {
			slog.Error("debug consumer: broker dropped the debug subscription", "error", err)
			select {
			case lost <- err:
			default:
			}
		}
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

func (dc *DebugConsumer) isStopped() bool {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	return dc.stopped
}

// closeChannel closes the channel at most once, whichever of Stop or a broker
// drop gets here first.
func (dc *DebugConsumer) closeChannel(ch debugChannel) {
	if ch == nil {
		return
	}
	dc.closeOnce.Do(func() { _ = ch.Close() })
}

// handleMessages broadcasts deliveries until stop closes (nil error) or the
// broker closes the delivery channel (connection lost): then it returns an error
// naming the NotifyClose reason read from closed. A nil stop never fires.
func (dc *DebugConsumer) handleMessages(stop <-chan struct{}, msgs <-chan amqp.Delivery, closed <-chan *amqp.Error) error {
	for {
		var d amqp.Delivery
		select {
		case <-stop:
			return nil
		case delivery, ok := <-msgs:
			if !ok {
				return closeReason(closed, dc.reasonWait)
			}
			d = delivery
		}
		// Nobody is watching: skip the id formatting, the payload scan and the
		// encoding. The consumer itself normally stops when the last client goes.
		if !dc.broadcaster.Active() {
			continue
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

		payload := objectPayload(d.Body)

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

// closeReason builds the error for a dropped delivery channel from the amqp
// NotifyClose reason, waiting up to wait (closeReasonWait when zero) for it.
func closeReason(closed <-chan *amqp.Error, wait time.Duration) error {
	if wait == 0 {
		wait = closeReasonWait
	}
	select {
	case reason := <-closed:
		if reason != nil {
			return fmt.Errorf("debug consumer: broker closed the channel: %w", reason)
		}
		return errors.New("debug consumer: broker closed the channel without a reason")
	case <-time.After(wait):
		return errors.New("debug consumer: delivery channel closed, no NotifyClose reason received")
	}
}
