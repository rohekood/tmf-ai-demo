package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

type ConsumerHandler func(ctx context.Context, payload []byte) error

// ConsumerOption configures a Consumer.
type ConsumerOption func(*rabbitConsumer)

// WithMessageTimeout sets a per-message processing deadline. Every message handler
// receives a context that expires after d, preventing a hung downstream RPC call
// (or slow handler) from blocking the consumer indefinitely.
// A zero value (the default) means no deadline — use only when the handler context
// already carries a deadline from elsewhere.
func WithMessageTimeout(d time.Duration) ConsumerOption {
	return func(c *rabbitConsumer) { c.msgTimeout = d }
}

// Retry and dead-letter defaults (docs/design/01_architecture_eda.md s.5.1-5.2).
const (
	// DefaultMaxRetries is the number of re-attempts after the first failed delivery
	// of a transient error (so a message is tried at most DefaultMaxRetries+1 times).
	DefaultMaxRetries = 3
	// DefaultRetryBackoff is the delay before the first retry; each further retry
	// doubles it (500ms, 1s, 2s).
	DefaultRetryBackoff = 500 * time.Millisecond

	// DeadLetterExchangeSuffix and DeadLetterQueueSuffix name the per-queue dead-letter
	// topology: queue "q.x" dead-letters to fanout exchange "q.x.dlx", which is bound to
	// queue "q.x.dlq".
	DeadLetterExchangeSuffix = ".dlx"
	DeadLetterQueueSuffix    = ".dlq"
)

// DefaultPrefetch is the number of unacknowledged deliveries the broker lets a consumer hold.
//
// Deliveries are handled one at a time, so a prefetch above 1 only hides the broker round trip
// between messages; it also means that while one handler is stuck (a retry backoff of up to 3.5s,
// or a hung handler bounded by WithMessageTimeout) up to DefaultPrefetch-1 other messages sit
// unacknowledged on this replica and cannot be taken by another replica: head-of-line blocking.
// 10 bounds that exposure (and the redelivery burst after a crash) without a per-message round
// trip. Override per consumer with WithPrefetch or per process with the PrefetchEnv variable.
const DefaultPrefetch = 10

// PrefetchEnv names the environment variable that overrides DefaultPrefetch for consumers that
// do not set WithPrefetch. A value that is not a non-negative integer is ignored.
const PrefetchEnv = "RABBITMQ_PREFETCH"

// WithPrefetch sets the QoS prefetch count: how many unacknowledged deliveries the broker sends
// this consumer ahead of its acks. 0 removes the bound (the broker pushes the whole queue).
// Negative values are ignored.
func WithPrefetch(n int) ConsumerOption {
	return func(c *rabbitConsumer) {
		if n >= 0 {
			c.prefetch = n
		}
	}
}

// DefaultShutdownGrace is how long Close waits for the handler that is running to finish and ack.
// It stays well under the Kubernetes terminationGracePeriodSeconds default of 30s, which a
// service also spends draining its HTTP server and closing its other consumers.
const DefaultShutdownGrace = 5 * time.Second

// WithShutdownGrace sets how long Close waits for the handler that is running (one per consumer:
// deliveries are handled serially) to finish and send its ack, so a message already handled is
// not redelivered on every deploy. A handler still running after d is abandoned: its message
// stays unacked and the broker redelivers it, as after a crash. 0 closes immediately, without
// waiting. Negative values are ignored. Close stops starting new handlers and aborts retry
// backoff at once; only the attempt in progress is waited for. Close must not be called from a
// handler of the same consumer: it would wait for itself and sit out the whole grace.
func WithShutdownGrace(d time.Duration) ConsumerOption {
	return func(c *rabbitConsumer) {
		if d >= 0 {
			c.shutdownGrace = d
		}
	}
}

// prefetchFromEnv returns the PrefetchEnv override, or DefaultPrefetch.
func prefetchFromEnv() int {
	if n, err := strconv.Atoi(os.Getenv(PrefetchEnv)); err == nil && n >= 0 {
		return n
	}
	return DefaultPrefetch
}

// WithMaxRetries sets how many times a transient failure is retried before the
// message is dead-lettered. Zero dead-letters on the first failure.
func WithMaxRetries(n int) ConsumerOption {
	return func(c *rabbitConsumer) { c.maxRetries = n }
}

// WithRetryBackoff sets the delay before the first retry; it doubles on each retry.
func WithRetryBackoff(d time.Duration) ConsumerOption {
	return func(c *rabbitConsumer) { c.retryBackoff = d }
}

// EffectiveRetryPolicy returns the retry policy a consumer built with opts applies to a failing
// delivery: DefaultMaxRetries and DefaultRetryBackoff unless WithMaxRetries / WithRetryBackoff
// override them. Options are opaque functions, so this is how a service asserts (in a test) what
// its consumer really retries with, e.g. when a cool-down is derived from the defaults.
func EffectiveRetryPolicy(opts ...ConsumerOption) RetryPolicy {
	c := &rabbitConsumer{maxRetries: DefaultMaxRetries, retryBackoff: DefaultRetryBackoff}
	for _, opt := range opts {
		opt(c)
	}
	return RetryPolicy{MaxRetries: c.maxRetries, Backoff: c.retryBackoff}
}

// WithDeadLetterExchange overrides the per-queue dead-letter exchange name (default
// "<queue>.dlx"), e.g. to share one exchange between queues. The exchange is declared
// as a durable fanout exchange; the queue's DLQ "<queue>.dlq" is bound to it.
func WithDeadLetterExchange(name string) ConsumerOption {
	return func(c *rabbitConsumer) { c.dlxName = name }
}

// DeadLetterHook is called when the consumer gives up on a message (a permanent error, or a transient
// one still failing after the retries), just before the message is rejected to the dead-letter
// exchange. ctx carries what a handler's ctx carries (user id, correlation id, routing key) and the
// per-message timeout; err is the last handler error. A hook is for a best-effort side effect (for
// example telling the user the command failed): it cannot change the outcome, the message is
// dead-lettered either way, and a hook that blocks delays the consumer, so keep it short. A panic in
// the hook is recovered and logged, and the message is still rejected.
type DeadLetterHook func(ctx context.Context, routingKey string, payload []byte, err error)

// WithDeadLetterHook registers a DeadLetterHook for every message the consumer dead-letters.
func WithDeadLetterHook(h DeadLetterHook) ConsumerOption {
	return func(c *rabbitConsumer) { c.deadLetterHook = h }
}

// WithQueueMessageTTL sets x-message-ttl on the queue the consumer declares: a message nobody took
// within d is dropped from the queue (dead-lettered, so it lands in the DLQ; bound the DLQ with
// WithDeadLetterQueueMaxLength). For RPC queues whose callers time out, so a backlog built while
// the consumer was down is not answered after nobody waits for it. Not hot-applicable: RabbitMQ
// refuses to redeclare an existing queue with other arguments, so changing it on a live queue means
// deleting and recreating the queue, and the broker definitions must carry the same value
// (topologytest checks both). d is rounded up to whole milliseconds; d <= 0 sets nothing.
func WithQueueMessageTTL(d time.Duration) ConsumerOption {
	return func(c *rabbitConsumer) {
		if d > 0 {
			c.queueTTL = d
		}
	}
}

// WithDeadLetterQueueMaxLength sets x-max-length on the "<queue>.dlq" the consumer declares, so a
// flood of dead letters (for example expired RPC queries) keeps the newest n and drops the oldest
// instead of growing without bound. n <= 0 sets nothing. Same redeclare caveat as WithQueueMessageTTL.
func WithDeadLetterQueueMaxLength(n int) ConsumerOption {
	return func(c *rabbitConsumer) {
		if n > 0 {
			c.dlqMaxLength = n
		}
	}
}

// QueueArguments returns the arguments a consumer built for queue with opts declares on the queue
// (dead-letter exchange included) and on its dead-letter queue. The broker definitions must hold
// exactly these; topologytest compares them.
func QueueArguments(queue string, opts ...ConsumerOption) (queueArgs, dlqArgs amqp.Table) {
	c := &rabbitConsumer{dlxName: queue + DeadLetterExchangeSuffix}
	for _, opt := range opts {
		opt(c)
	}
	return c.queueArguments(), c.dlqArguments()
}

func (c *rabbitConsumer) queueArguments() amqp.Table {
	args := amqp.Table{"x-dead-letter-exchange": c.dlxName}
	if c.queueTTL > 0 {
		args["x-message-ttl"] = int64((c.queueTTL + time.Millisecond - 1) / time.Millisecond)
	}
	return args
}

func (c *rabbitConsumer) dlqArguments() amqp.Table {
	if c.dlqMaxLength <= 0 {
		return nil
	}
	return amqp.Table{"x-max-length": int64(c.dlqMaxLength)}
}

// ErrPermanent marks an error that retrying cannot fix. Handlers wrap with Permanent.
var ErrPermanent = errors.New("permanent error")

type permanentError struct{ err error }

func (e permanentError) Error() string        { return e.err.Error() }
func (e permanentError) Unwrap() error        { return e.err }
func (e permanentError) Is(target error) bool { return target == ErrPermanent }

// Permanent marks err as non-retryable: the consumer dead-letters the message on the
// first failure instead of retrying. Permanent(nil) is nil.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err: err}
}

// IsPermanent reports whether err must not be retried: it was marked with Permanent, is a
// JSON decoding error (a malformed payload never becomes valid on redelivery), or is a
// PostgreSQL data exception (SQLSTATE class 22, for example 22P02 "invalid input syntax for
// type uuid"): the database rejected the value itself, so the same message fails again.
// Every other database error (connection loss, deadlock, serialization failure, timeout, ...)
// stays transient.
func IsPermanent(err error) bool {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	return errors.Is(err, ErrPermanent) || errors.As(err, &syntaxErr) || errors.As(err, &typeErr) || isDataException(err)
}

// dataExceptionClass is the SQLSTATE class of PostgreSQL data exceptions.
const dataExceptionClass = "22"

// isDataException reports whether err wraps a database error (pgconn.PgError and anything else
// exposing SQLState() string, so pkg needs no driver dependency) of the data exception class.
func isDataException(err error) bool {
	var sqlErr interface{ SQLState() string }
	return errors.As(err, &sqlErr) && strings.HasPrefix(sqlErr.SQLState(), dataExceptionClass)
}

type Consumer interface {
	Subscribe(topic string, handler ConsumerHandler) error
	Close() error
}

type rabbitConsumer struct {
	conn      *amqp.Connection
	channel   *amqp.Channel
	exName    string
	queueName string
	ownsConn  bool

	msgTimeout   time.Duration
	maxRetries   int
	retryBackoff time.Duration
	dlxName      string
	prefetch     int
	queueTTL     time.Duration
	dlqMaxLength int

	shutdownGrace time.Duration
	// chClosed is the channel's close notification, registered once when the channel is opened
	// (never per Close, so it cannot race the channel shutting down). amqp091 closes it when the
	// channel or its connection dies, which is when the in-flight ack can no longer succeed.
	chClosed <-chan *amqp.Error

	deadLetterHook DeadLetterHook
	qos            func(prefetch int) error             // channel.Qos; replaceable in tests
	consume        func() (<-chan amqp.Delivery, error) // channel.Consume on the queue; replaceable in tests

	done      chan struct{}
	closeOnce sync.Once
	// flightMu guards closing done and the busy handoff: the dispatch loop either sees done closed
	// and starts nothing, or has published busy before Close reads it, so Close never misses a
	// handler that is about to run.
	flightMu sync.Mutex
	busy     chan struct{} // closed when the latest delivery is settled; nil before the first
	// stopped is set when the delivery stream ended without Close: the broker cancelled the
	// consumer or closed its channel while the connection stayed up. Nothing resubscribes it.
	stopped atomic.Bool

	mu       sync.RWMutex
	handlers []subscription
	started  bool
}

type subscription struct {
	topic   string
	handler ConsumerHandler
}

func NewConsumer(url, exchangeName, queueName string, opts ...ConsumerOption) (Consumer, error) {
	conn, err := amqp.Dial(url)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to rabbitmq: %w", err)
	}

	consumer, err := newConsumer(conn, exchangeName, queueName, true, opts...)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return consumer, nil
}

// NewConsumerWithConnection creates a Consumer using an existing AMQP connection.
// The caller is responsible for closing the connection when done; Close() will
// only close the channel, not the shared connection.
func NewConsumerWithConnection(conn *amqp.Connection, exchangeName, queueName string, opts ...ConsumerOption) (Consumer, error) {
	return newConsumer(conn, exchangeName, queueName, false, opts...)
}

func newConsumer(conn *amqp.Connection, exchangeName, queueName string, ownsConn bool, opts ...ConsumerOption) (Consumer, error) {
	ch, err := conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("failed to open channel: %w", err)
	}

	if os.Getenv("RABBITMQ_PASSIVE_DECLARE") == "true" {
		err = ch.ExchangeDeclarePassive(exchangeName, "topic", true, false, false, false, nil)
	} else {
		err = ch.ExchangeDeclare(exchangeName, "topic", true, false, false, false, nil)
	}
	if err != nil {
		_ = ch.Close()
		return nil, fmt.Errorf("failed to declare exchange: %w", err)
	}

	c := &rabbitConsumer{
		conn:          conn,
		channel:       ch,
		exName:        exchangeName,
		ownsConn:      ownsConn,
		maxRetries:    DefaultMaxRetries,
		retryBackoff:  DefaultRetryBackoff,
		dlxName:       queueName + DeadLetterExchangeSuffix,
		prefetch:      prefetchFromEnv(),
		shutdownGrace: DefaultShutdownGrace,
		done:          make(chan struct{}),
		chClosed:      ch.NotifyClose(make(chan *amqp.Error, 1)),
		qos:           func(n int) error { return ch.Qos(n, 0, false) },
	}
	c.consume = func() (<-chan amqp.Delivery, error) {
		return ch.Consume(c.queueName, "", false, false, false, false, nil) // manual ack
	}
	for _, opt := range opts {
		opt(c)
	}

	var q amqp.Queue
	if os.Getenv("RABBITMQ_PASSIVE_DECLARE") == "true" {
		// Topology (including the DLX arguments) is provisioned externally.
		q, err = ch.QueueDeclarePassive(queueName, true, false, false, false, nil)
	} else {
		q, err = c.declareWithDeadLetter(queueName)
	}
	if err != nil {
		_ = ch.Close()
		return nil, fmt.Errorf("failed to declare queue: %w", err)
	}
	c.queueName = q.Name
	trackConsumer(c)
	return c, nil
}

// declareWithDeadLetter declares the dead-letter exchange, the DLQ and its binding,
// then the queue itself with x-dead-letter-exchange pointing at the DLX (and the arguments the
// options add, see QueueArguments).
func (c *rabbitConsumer) declareWithDeadLetter(queueName string) (amqp.Queue, error) {
	dlq := queueName + DeadLetterQueueSuffix
	steps := []func() error{
		func() error { return c.channel.ExchangeDeclare(c.dlxName, "fanout", true, false, false, false, nil) },
		func() error {
			_, err := c.channel.QueueDeclare(dlq, true, false, false, false, c.dlqArguments())
			return err
		},
		func() error { return c.channel.QueueBind(dlq, "", c.dlxName, false, nil) },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return amqp.Queue{}, fmt.Errorf("dead-letter topology: %w", err)
		}
	}
	return c.channel.QueueDeclare(queueName, true, false, false, false, c.queueArguments())
}

// startConsuming sets the prefetch and opens the delivery stream. Callers hold c.mu.
func (c *rabbitConsumer) startConsuming() (<-chan amqp.Delivery, error) {
	if err := c.qos(c.prefetch); err != nil {
		return nil, fmt.Errorf("failed to set prefetch: %w", err)
	}
	msgs, err := c.consume()
	if err != nil {
		return nil, fmt.Errorf("failed to start consuming: %w", err)
	}
	return msgs, nil
}

func (c *rabbitConsumer) Subscribe(topic string, handler ConsumerHandler) error {
	slog.Info("[DEBUG] Binding queue to topic", "queue", c.queueName, "topic", topic, "exchange", c.exName)
	err := c.channel.QueueBind(
		c.queueName,
		topic,
		c.exName,
		false,
		nil,
	)
	if err != nil {
		return fmt.Errorf("failed to bind queue: %w", err)
	}
	slog.Info("[DEBUG] Queue binding successful", "queue", c.queueName, "topic", topic)

	// Serialize the first Subscribe's start-up under the mutex so `started` flips only once
	// Qos and Consume both succeeded; a failed start drops the handler and stays retryable.
	c.mu.Lock()
	if c.started {
		c.handlers = append(c.handlers, subscription{topic: topic, handler: handler})
		c.mu.Unlock()
		return nil
	}
	msgs, err := c.startConsuming()
	if err != nil {
		c.mu.Unlock()
		return err
	}
	c.handlers = append(c.handlers, subscription{topic: topic, handler: handler})
	c.started = true
	c.mu.Unlock()
	slog.Info("[DEBUG] Consumer started on queue", "queue", c.queueName, "topic", topic)

	// Use a ready channel to ensure goroutine has started before returning
	ready := make(chan struct{})

	go func() {
		slog.Info("[DEBUG] Consumer goroutine running", "queue", c.queueName, "topic", topic)
		close(ready)

		for d := range msgs {
			// Close waits only for the handler already running: deliveries the client already
			// buffered must not run their handler (their ack would fail on the closed channel and
			// the broker would redeliver them, processing twice). Leave them unacked; the broker
			// requeues them.
			finished, ok := c.beginHandling()
			if !ok {
				return
			}
			slog.Info("[DEBUG] Message received on queue", "queue", c.queueName, "routingKey", d.RoutingKey, "replyTo", d.ReplyTo, "correlationId", d.CorrelationId)
			handler, found := c.handlerForRoutingKey(d.RoutingKey)
			if !found {
				slog.Warn("No handler registered for routing key", "routingKey", d.RoutingKey, "queue", c.queueName)
				_ = d.Ack(false)
				close(finished)
				continue
			}

			c.process(d, handler)
			close(finished)
		}
		c.streamEnded()
	}()

	<-ready

	return nil
}

// beginHandling marks the dispatch loop busy with one delivery. It reports false, starting
// nothing, once Close has begun. finished must be closed when the delivery is settled.
func (c *rabbitConsumer) beginHandling() (finished chan struct{}, ok bool) {
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	select {
	case <-c.done:
		return nil, false
	default:
	}
	c.busy = make(chan struct{})
	return c.busy, true
}

// markClosing ends new work (and aborts retry backoff) and returns the channel that is closed
// when the latest delivery is settled, nil when none was ever handled.
func (c *rabbitConsumer) markClosing() <-chan struct{} {
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	c.closeOnce.Do(func() { close(c.done) })
	return c.busy
}

// process runs the handler for one delivery; its logs carry the delivery's routing key (a queue
// bound to several keys has one loop, so the first subscribed topic says nothing about the
// message). Success acks. A permanent error, or a
// transient one that still fails after maxRetries retries (exponential backoff), is
// rejected without requeue so the broker routes it to the queue's dead-letter exchange.
// The message stays unacked while it is being retried, so a crash redelivers it.
func (c *rabbitConsumer) process(d amqp.Delivery, handler ConsumerHandler) {
	policy := RetryPolicy{MaxRetries: c.maxRetries, Backoff: c.retryBackoff}
	attempts, err := Retry(context.Background(), c.done, policy,
		func() error { return c.invoke(d, handler) },
		func(attempt int, err error, delay time.Duration) {
			slog.Warn("Transient failure processing message, retrying", "error", err, "routingKey", d.RoutingKey,
				"queue", c.queueName, "attempt", attempt, "retryIn", delay.String())
		})
	switch {
	case err == nil:
		_ = d.Ack(false)
	case errors.Is(err, ErrRetryAborted):
		// closing: leave unacked, the broker redelivers it
	default:
		slog.Error("Failed to process message, dead-lettering", "error", err, "routingKey", d.RoutingKey,
			"queue", c.queueName, "attempts", attempts, "permanent", IsPermanent(err))
		c.runDeadLetterHook(d, err)
		_ = d.Nack(false, false)
	}
}

// runDeadLetterHook calls the dead-letter hook, if any, for a message being rejected.
func (c *rabbitConsumer) runDeadLetterHook(d amqp.Delivery, err error) {
	if c.deadLetterHook == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("Dead-letter hook panicked, continuing to reject the message",
				"routingKey", d.RoutingKey, "panic", r, "queue", c.queueName)
		}
	}()
	ctx, cancel := c.deliveryContext(d)
	defer cancel()
	c.deadLetterHook(ctx, d.RoutingKey, d.Body, err)
}

// invoke runs the handler once with a fresh per-attempt context.
func (c *rabbitConsumer) invoke(d amqp.Delivery, handler ConsumerHandler) error {
	ctx, cancel := c.deliveryContext(d)
	defer cancel()
	return handler(ctx, d.Body)
}

// deliveryContext is the context a handler (or the dead-letter hook) gets for a delivery: the
// per-message deadline plus the user id, correlation id, reply-to and routing key.
func (c *rabbitConsumer) deliveryContext(d amqp.Delivery) (context.Context, context.CancelFunc) {
	var cancel context.CancelFunc
	ctx := context.Background()
	if c.msgTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, c.msgTimeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}

	if val, ok := d.Headers[HeaderCorrelationID].(string); ok {
		ctx = context.WithValue(ctx, ContextKeyCorrelationID, val)
	}
	if val, ok := d.Headers[HeaderUserID].(string); ok {
		ctx = context.WithValue(ctx, ContextKeyUserID, val)
	}

	if d.ReplyTo != "" {
		slog.Debug("Consumer received ReplyTo", "replyTo", d.ReplyTo)
		ctx = context.WithValue(ctx, ContextKeyReplyTo, d.ReplyTo)
	}

	ctx = context.WithValue(ctx, ContextKeyRoutingKey, d.RoutingKey)

	if d.CorrelationId != "" {
		if ctx.Value(ContextKeyCorrelationID) == nil {
			ctx = context.WithValue(ctx, ContextKeyCorrelationID, d.CorrelationId)
		}
		ctx = context.WithValue(ctx, ContextKeyAMQPCorrelationID, d.CorrelationId)
	}
	return ctx, cancel
}

func (c *rabbitConsumer) handlerForRoutingKey(routingKey string) (ConsumerHandler, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, sub := range c.handlers {
		if sub.topic == routingKey {
			return sub.handler, true
		}
	}

	for _, sub := range c.handlers {
		if topicMatches(sub.topic, routingKey) {
			return sub.handler, true
		}
	}

	return nil, false
}

func topicMatches(bindingKey, routingKey string) bool {
	bindingParts := strings.Split(bindingKey, ".")
	routingParts := strings.Split(routingKey, ".")

	return topicPartsMatch(bindingParts, routingParts)
}

func topicPartsMatch(bindingParts, routingParts []string) bool {
	for len(bindingParts) > 0 {
		part := bindingParts[0]
		bindingParts = bindingParts[1:]

		switch part {
		case "#":
			return true
		case "*":
			if len(routingParts) == 0 {
				return false
			}
			routingParts = routingParts[1:]
		default:
			if len(routingParts) == 0 || routingParts[0] != part {
				return false
			}
			routingParts = routingParts[1:]
		}
	}

	return len(routingParts) == 0
}

// streamEnded runs when the delivery stream closes. Unless Close ended it, the consumer is dead
// on a healthy connection and the health signal (Supervisor.ConsumersHealthy) turns red.
func (c *rabbitConsumer) streamEnded() {
	select {
	case <-c.done:
	default:
		c.stopped.Store(true)
		slog.Error("Consumer delivery stream ended unexpectedly, no longer consuming", "queue", c.queueName)
	}
}

func (c *rabbitConsumer) Close() error {
	untrackConsumer(c)
	c.awaitInFlight(c.markClosing())
	err := c.channel.Close()
	if c.ownsConn {
		// Always release a connection we dialed, even if the channel could not be closed cleanly.
		err = errors.Join(err, c.conn.Close())
	}
	return err
}

// awaitInFlight waits, for at most the shutdown grace, for the handler running when Close began.
// A channel or connection that is already dead, or dies during the wait, ends it at once: the ack
// cannot be sent and the broker has requeued the delivery, so waiting would only delay the
// Supervisor's reconnect by one grace per consumer. c.chClosed covers both cases (amqp091 closes
// it on shutdown, and a closed channel is always ready), so no separate IsClosed check is needed.
func (c *rabbitConsumer) awaitInFlight(finished <-chan struct{}) {
	if finished == nil {
		return
	}
	timer := time.NewTimer(c.shutdownGrace)
	defer timer.Stop()
	select {
	case <-finished:
	case closeErr := <-c.chClosed: // the channel or connection died during the wait
		_ = closeErr // errcheck treats a receive of *amqp.Error as an unchecked error
	case <-timer.C:
		slog.Warn("Consumer closed with a handler still running, its message will be redelivered",
			"queue", c.queueName, "grace", c.shutdownGrace.String())
	}
}
