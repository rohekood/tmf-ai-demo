package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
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
// responsibility for the message). It also covers a sibling in-flight publish whose confirm was
// lost because another publish's timeout discarded the shared channel: the broker may already
// have routed that message. ErrNacked is retryable, but a retry can duplicate the message, so
// consumers must be idempotent.
var ErrNacked = errors.New("rabbitmq: publish was nacked by the broker")

type mandatoryKey struct{}

// WithMandatory marks a Publish as mandatory: if the exchange has no queue bound for the routing
// key, the broker returns the message and Publish fails with ErrUnroutable instead of the message
// being silently dropped.
//
// It is opt-in because a topic exchange legitimately drops events nobody subscribes to (most of
// this system's domain events have no consumer in some deployments), and failing those would
// retry them into a DEAD outbox state. Use it for messages that must have a receiver.
//
// A mandatory publish sets Publishing.MessageId to a per-publisher unique value (it is how the
// broker's return is matched to the publish), overwriting any MessageId the caller set.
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

// maxInFlight bounds the publishes awaiting a confirm at once on one Publisher. It also bounds
// the basic.return backlog (see returnBuffer), so the listener is not expected to fill.
const maxInFlight = 64

// returnBuffer is the capacity of the basic.return listener. Each in-flight publish yields at
// most one return; the factor of two leaves room for returns of publishes already abandoned
// that nobody has drained yet. If the listener did fill, amqp091 would block the connection's
// reader for up to 5s and then drop the return, which would surface as a successful publish;
// the sizing makes that unreachable in practice.
const returnBuffer = 2 * maxInFlight

// rabbitPublisher publishes with publisher confirms. Every publish waits for the broker's ack;
// a nack, a mandatory return (opt-in, WithMandatory), a confirm timeout or a broker-closed channel
// make it return an error, so callers (the outbox workers) keep the event and retry instead of losing it.
//
// Publishes are pipelined: p.mu is held only while the channel is (re)opened and the message is
// written, and the confirm is awaited outside it, so concurrent publishes overlap their broker
// round trips. amqp091 assigns delivery tags in write order and resolves each publish's
// DeferredConfirmation individually, so an ack or nack always reaches the right caller. A
// mandatory return carries no delivery tag, so mandatory publishes get a unique MessageId and
// the return is matched on it (see pubChannel).
//
// The channel is reopened after the broker closes it (for example a publish to a missing
// exchange). When the publisher dialled its own connection (NewPublisher) it also redials after
// a connection loss; with a caller-supplied connection (NewPublisherWithConnection) it can only
// reopen the channel on that connection, whose lifecycle the caller owns.
type rabbitPublisher struct {
	conn    atomic.Pointer[amqp.Connection]
	dial    func() (*amqp.Connection, error) // nil when the connection is owned by the caller
	closing atomic.Bool

	mu sync.Mutex // guards ch; held while (re)opening the channel and writing a publish
	ch *pubChannel

	inflight       chan struct{} // semaphore: one slot per publish awaiting its confirm
	confirmTimeout time.Duration
	waitConfirm    func(ctx context.Context, dc *amqp.DeferredConfirmation) (bool, error) // test seam around the confirm wait
	seq            atomic.Uint64                                                          // source of MessageIds for mandatory publishes
}

// pubChannel is one confirm-mode channel plus the bookkeeping that matches basic.return
// deliveries to the publish they belong to. A new one is made whenever the channel is reopened,
// so nothing carries over from a channel whose state is unknown.
type pubChannel struct {
	ch      *amqp.Channel
	returns <-chan amqp.Return

	mu      sync.Mutex
	pending map[string]struct{}    // MessageIds of mandatory publishes awaiting their outcome
	got     map[string]amqp.Return // returns received for a pending MessageId
}

// expect registers a mandatory publish before it is written.
func (c *pubChannel) expect(id string) {
	c.mu.Lock()
	c.pending[id] = struct{}{}
	c.mu.Unlock()
}

// finish drains the return listener and reports (and forgets) the return for id, if any. The
// broker sends basic.return before the basic.ack of the same message and amqp091 delivers both
// from one goroutine, so a return is already queued when its confirm resolves: calling finish
// after the confirm cannot miss it, however many other publishes drained the queue meanwhile.
func (c *pubChannel) finish(id string) (amqp.Return, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for drained := false; !drained; {
		select {
		case r, ok := <-c.returns:
			if !ok { // channel closed
				drained = true
			} else if _, mine := c.pending[r.MessageId]; mine {
				c.got[r.MessageId] = r
			}
		default:
			drained = true
		}
	}
	r, ok := c.got[id]
	delete(c.got, id)
	delete(c.pending, id)
	return r, ok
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

// waitDeferredConfirm is the default confirm wait. It must stay free of shared state or locks:
// publishes overlap their confirm waits.
func waitDeferredConfirm(ctx context.Context, dc *amqp.DeferredConfirmation) (bool, error) {
	return dc.WaitContext(ctx)
}

func newRabbitPublisher(conn *amqp.Connection) (*rabbitPublisher, error) {
	p := &rabbitPublisher{
		inflight:       make(chan struct{}, maxInFlight),
		confirmTimeout: confirmTimeout,
		waitConfirm:    waitDeferredConfirm,
	}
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
	p.ch = &pubChannel{
		ch:      ch,
		returns: ch.NotifyReturn(make(chan amqp.Return, returnBuffer)),
		pending: map[string]struct{}{},
		got:     map[string]amqp.Return{},
	}
	return nil
}

// ensureChannel returns a usable channel, reopening it (and, for an owned connection,
// redialling) when the previous one is gone. Caller holds p.mu.
func (p *rabbitPublisher) ensureChannel() (*pubChannel, error) {
	if p.closing.Load() {
		return nil, amqp.ErrClosed
	}
	if p.ch != nil && !p.ch.ch.IsClosed() {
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

// discardChannel drops pc after a failure whose state is unknown (a confirm timeout or a failed
// write), so the next publish gets a fresh channel. Closing it resolves every other confirm
// still pending on it as a nack, so those publishes fail with ErrNacked rather than hang. A
// discard that arrives after the channel was already replaced leaves the replacement alone. The
// close runs in the background: on a stalled connection it would otherwise block the caller.
func (p *rabbitPublisher) discardChannel(pc *pubChannel) {
	p.mu.Lock()
	if p.ch == pc {
		p.ch = nil
	}
	p.mu.Unlock()
	go func() { _ = pc.ch.Close() }()
}

func (p *rabbitPublisher) DeclareTopicExchange(name string, durable, autoDelete, internal, noWait bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	pc, err := p.ensureChannel()
	if err != nil {
		return err
	}
	ch := pc.ch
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
	select {
	case p.inflight <- struct{}{}:
		defer func() { <-p.inflight }()
	case <-ctx.Done():
		return ctx.Err()
	}

	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, p.confirmTimeout)
	defer cancel()

	pc, dc, id, err := p.send(ctx, exchange, key, mandatory, msg)
	if err != nil {
		if pc != nil {
			p.abandon(caller, pc, id)
		}
		return err
	}
	acked, err := p.waitConfirm(ctx, dc)
	if err != nil {
		p.abandon(caller, pc, id)
		return fmt.Errorf("no publisher confirm: %w", err)
	}
	r, returned := pc.finish(id)
	if !acked {
		// Also the outcome when the channel closed (for example a missing exchange, or a
		// sibling publish's timeout discarding it): amqp091 resolves outstanding confirms as
		// nacks on shutdown.
		return fmt.Errorf("%w (exchange %q, key %q)", ErrNacked, exchange, key)
	}
	if returned {
		return fmt.Errorf("%w (exchange %q, key %q: %d %s)", ErrUnroutable, exchange, key, r.ReplyCode, r.ReplyText)
	}
	return nil
}

// send writes the message on a usable channel under p.mu and returns the channel it went out
// on with the deferred confirm. pc is non-nil when the write was attempted.
func (p *rabbitPublisher) send(ctx context.Context, exchange, key string, mandatory bool, msg amqp.Publishing) (*pubChannel, *amqp.DeferredConfirmation, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	pc, err := p.ensureChannel()
	if err != nil {
		return nil, nil, "", err
	}
	id := ""
	if mandatory {
		id = strconv.FormatUint(p.seq.Add(1), 10)
		msg.MessageId = id
		pc.expect(id)
	}
	dc, err := pc.ch.PublishWithDeferredConfirmWithContext(ctx, exchange, key, mandatory, false, msg)
	if err != nil {
		return pc, nil, id, fmt.Errorf("failed to publish: %w", err)
	}
	return pc, dc, id, nil
}

// abandon cleans up after a publish that ended without a confirm. Unless the caller's own
// context ended it (which says nothing about the channel, and must not fail every other publish
// pipelined on it), the channel's state is unknown, so it is discarded.
func (p *rabbitPublisher) abandon(caller context.Context, pc *pubChannel, id string) {
	pc.finish(id)
	if caller.Err() == nil {
		p.discardChannel(pc)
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
