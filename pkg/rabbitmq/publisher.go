package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Publisher interface to allow mocking
type Publisher interface {
	Publish(ctx context.Context, exchange, routingKey string, body any) error
	PublishToQueue(ctx context.Context, queueName string, correlationID string, body any) error
	DeclareTopicExchange(name string, durable, autoDelete, internal, noWait bool) error
	Close() error
}

// ErrUnroutable is returned by Publish when the broker returned the message because no queue
// is bound for the routing key (the message was published mandatory).
var ErrUnroutable = errors.New("rabbitmq: message returned by the broker as unroutable")

// ErrNacked is returned when the broker negatively acknowledged a publish (it did not take
// responsibility for the message).
var ErrNacked = errors.New("rabbitmq: publish was nacked by the broker")

type mandatoryKey struct{}

// WithMandatory marks a Publish as mandatory: if the exchange has no queue bound for the routing
// key, the broker returns the message and Publish fails with ErrUnroutable instead of the message
// being silently dropped.
//
// It is opt-in because a topic exchange legitimately drops events nobody subscribes to (most of
// this system's domain events have no consumer in some deployments), and failing those would
// retry them into a DEAD outbox state. Use it for messages that must have a receiver.
func WithMandatory(ctx context.Context) context.Context {
	return context.WithValue(ctx, mandatoryKey{}, true)
}

func isMandatory(ctx context.Context) bool {
	v, _ := ctx.Value(mandatoryKey{}).(bool)
	return v
}

// confirmTimeout bounds how long a publish waits for the broker's confirm when the caller's
// context carries no earlier deadline.
const confirmTimeout = 5 * time.Second

// returnBuffer is the capacity of the basic.return listener. Publishes are serialised and the
// buffer is drained after every confirm, so one slot would do; the slack keeps the connection's
// reader goroutine from ever blocking on it.
const returnBuffer = 16

// rabbitPublisher publishes with publisher confirms. Every publish waits for the broker's ack;
// a nack, a mandatory return (opt-in, WithMandatory), a confirm timeout or a broker-closed channel
// make it return an error, so callers (the outbox workers) keep the event and retry instead of losing it.
//
// The channel is reopened after the broker closes it (for example a publish to a missing
// exchange). When the publisher dialled its own connection (NewPublisher) it also redials after
// a connection loss; with a caller-supplied connection (NewPublisherWithConnection) it can only
// reopen the channel on that connection, whose lifecycle the caller owns.
type rabbitPublisher struct {
	conn    atomic.Pointer[amqp.Connection]
	dial    func() (*amqp.Connection, error) // nil when the connection is owned by the caller
	closing atomic.Bool

	mu      sync.Mutex // guards ch and returns, and serialises publishes
	ch      *amqp.Channel
	returns chan amqp.Return
}

func NewPublisher(url string) (Publisher, error) {
	return newPublisher(amqp.Dial, url)
}

func newPublisher(dial func(string) (*amqp.Connection, error), url string) (Publisher, error) {
	conn, err := dial(url)
	if err != nil {
		return nil, fmt.Errorf("failed to connect: %w", err)
	}

	p, err := newRabbitPublisher(conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	p.dial = func() (*amqp.Connection, error) { return dial(url) }
	return p, nil
}

// NewPublisherWithConnection creates a Publisher using an existing AMQP connection.
// The caller is responsible for closing the connection when done.
func NewPublisherWithConnection(conn *amqp.Connection) (Publisher, error) {
	return newRabbitPublisher(conn)
}

func newRabbitPublisher(conn *amqp.Connection) (*rabbitPublisher, error) {
	p := &rabbitPublisher{}
	p.conn.Store(conn)
	if err := p.openChannel(conn); err != nil {
		return nil, err
	}
	return p, nil
}

// openChannel opens a channel in confirm mode with a return listener. Caller holds p.mu (or is
// the constructor).
func (p *rabbitPublisher) openChannel(conn *amqp.Connection) error {
	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("failed to open channel: %w", err)
	}
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		return fmt.Errorf("failed to enable publisher confirms: %w", err)
	}
	p.returns = ch.NotifyReturn(make(chan amqp.Return, returnBuffer))
	p.ch = ch
	return nil
}

// ensureChannel returns a usable channel, reopening it (and, for an owned connection,
// redialling) when the previous one is gone. Caller holds p.mu.
func (p *rabbitPublisher) ensureChannel() (*amqp.Channel, error) {
	if p.closing.Load() {
		return nil, amqp.ErrClosed
	}
	if p.ch != nil && !p.ch.IsClosed() {
		return p.ch, nil
	}
	conn := p.conn.Load()
	if conn.IsClosed() && p.dial != nil {
		fresh, err := p.dial()
		if err != nil {
			return nil, fmt.Errorf("failed to reconnect: %w", err)
		}
		p.conn.Store(fresh)
		if p.closing.Load() { // Close ran while dialling: it closed the old connection
			_ = fresh.Close()
			return nil, amqp.ErrClosed
		}
		conn = fresh
	}
	if err := p.openChannel(conn); err != nil {
		p.ch = nil
		return nil, err
	}
	return p.ch, nil
}

// discardChannel drops the channel after a failure whose state is unknown (a confirm timeout or
// a failed write), so late returns or confirms cannot be attributed to a later publish. The close
// runs in the background: on a stalled connection it would otherwise block while p.mu is held.
func (p *rabbitPublisher) discardChannel() {
	ch := p.ch
	p.ch = nil
	go func() { _ = ch.Close() }()
}

func (p *rabbitPublisher) DeclareTopicExchange(name string, durable, autoDelete, internal, noWait bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	ch, err := p.ensureChannel()
	if err != nil {
		return err
	}
	if os.Getenv("RABBITMQ_PASSIVE_DECLARE") == "true" {
		return ch.ExchangeDeclarePassive(name, "topic", durable, autoDelete, internal, noWait, nil)
	}
	return ch.ExchangeDeclare(name, "topic", durable, autoDelete, internal, noWait, nil)
}

// Publish sends the message and waits for the broker's confirm. It returns an error (and the
// caller must treat the message as not sent) when the exchange is missing, the broker nacks
// (ErrNacked), or no confirm arrives before ctx is done or confirmTimeout passes. With
// WithMandatory(ctx) it also fails with ErrUnroutable when no queue is bound for the routing key.
//
// Mandatory never applies on the default exchange (""): there the message is an RPC reply
// addressed to a requester's exclusive reply queue (customer-management and party-management
// reply this way), and a requester that already went away is expected, not a failure.
func (p *rabbitPublisher) Publish(ctx context.Context, exchange, routingKey string, body any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("failed to marshal body: %w", err)
	}

	headers := injectContextHeaders(ctx)
	correlationID, _ := headers[HeaderCorrelationID].(string)

	return p.publishConfirmed(ctx, exchange, routingKey, exchange != "" && isMandatory(ctx), amqp.Publishing{
		ContentType:   "application/json",
		Headers:       headers,
		CorrelationId: correlationID,
		Body:          data,
	})
}

// PublishToQueue sends via the default exchange and waits for the broker's confirm. It is not
// mandatory: it carries RPC replies, and a reply whose requester already went away (its
// exclusive reply queue is gone) is expected and must not fail the handler.
func (p *rabbitPublisher) PublishToQueue(ctx context.Context, queueName string, correlationID string, body any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("failed to marshal body: %w", err)
	}

	return p.publishConfirmed(ctx,
		"",        // Default exchange
		queueName, // Routing Key = Queue Name
		false,
		amqp.Publishing{
			ContentType:   "application/json",
			Headers:       injectContextHeaders(ctx),
			CorrelationId: correlationID,
			Body:          data,
		},
	)
}

func (p *rabbitPublisher) publishConfirmed(ctx context.Context, exchange, key string, mandatory bool, msg amqp.Publishing) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	ch, err := p.ensureChannel()
	if err != nil {
		return err
	}
	drainReturns(p.returns) // a stale return must not fail this publish

	ctx, cancel := context.WithTimeout(ctx, confirmTimeout)
	defer cancel()

	dc, err := ch.PublishWithDeferredConfirmWithContext(ctx, exchange, key, mandatory, false, msg)
	if err != nil {
		p.discardChannel()
		return fmt.Errorf("failed to publish: %w", err)
	}
	acked, err := dc.WaitContext(ctx)
	if err != nil {
		p.discardChannel()
		return fmt.Errorf("no publisher confirm: %w", err)
	}
	if !acked {
		// Also the outcome when the broker closed the channel (for example a missing
		// exchange): amqp091 resolves outstanding confirms as nacks on shutdown.
		return fmt.Errorf("%w (exchange %q, key %q)", ErrNacked, exchange, key)
	}
	select {
	case r := <-p.returns:
		return fmt.Errorf("%w (exchange %q, key %q: %d %s)", ErrUnroutable, exchange, key, r.ReplyCode, r.ReplyText)
	default:
		return nil
	}
}

func drainReturns(c <-chan amqp.Return) {
	for {
		select {
		case <-c:
		default:
			return
		}
	}
}

// closeTimeout bounds how long Close waits on the broker.
const closeTimeout = 2 * time.Second

// Close closes the connection (and with it the channel). It deliberately neither takes p.mu
// nor closes the channel first: a Publish stalled in a TCP write holds both the mutex and the
// connection's write lock, so a graceful channel close would block behind it forever.
// CloseDeadline sets a deadline on the socket, which fails the stalled write and lets the
// close finish.
//
// Like RPCClient.Close, it treats an already-closed connection (amqp.ErrClosed) as success, so
// closing twice, or after the broker dropped the connection, is not a failure; any other close
// error is returned to the caller.
func (p *rabbitPublisher) Close() error {
	p.closing.Store(true) // stops any later Publish from reopening the channel or redialling
	if err := p.conn.Load().CloseDeadline(time.Now().Add(closeTimeout)); !errors.Is(err, amqp.ErrClosed) {
		return err
	}
	return nil
}
