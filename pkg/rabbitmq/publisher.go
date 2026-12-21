package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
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

type rabbitPublisher struct {
	conn *amqp.Connection
	ch   *amqp.Channel
	mu   sync.Mutex
}

func NewPublisher(url string) (Publisher, error) {
	return newPublisher(amqp.Dial, url)
}

func newPublisher(dial func(string) (*amqp.Connection, error), url string) (Publisher, error) {
	conn, err := dial(url)
	if err != nil {
		return nil, fmt.Errorf("failed to connect: %w", err)
	}

	pub, err := NewPublisherWithConnection(conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return pub, nil
}

// NewPublisherWithConnection creates a Publisher using an existing AMQP connection.
// The caller is responsible for closing the connection when done.
func NewPublisherWithConnection(conn *amqp.Connection) (Publisher, error) {
	ch, err := conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("failed to open channel: %w", err)
	}

	return &rabbitPublisher{
		conn: conn,
		ch:   ch,
	}, nil
}

func (p *rabbitPublisher) DeclareTopicExchange(name string, durable, autoDelete, internal, noWait bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if os.Getenv("RABBITMQ_PASSIVE_DECLARE") == "true" {
		return p.ch.ExchangeDeclarePassive(name, "topic", durable, autoDelete, internal, noWait, nil)
	}
	return p.ch.ExchangeDeclare(name, "topic", durable, autoDelete, internal, noWait, nil)
}

func (p *rabbitPublisher) Publish(ctx context.Context, exchange, routingKey string, body any) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("failed to marshal body: %w", err)
	}

	headers := injectContextHeaders(ctx)
	correlationID, _ := headers[HeaderCorrelationID].(string)

	return p.ch.PublishWithContext(ctx,
		exchange,
		routingKey,
		false, // mandatory
		false, // immediate
		amqp.Publishing{
			ContentType:   "application/json",
			Headers:       headers,
			CorrelationId: correlationID,
			Body:          data,
		},
	)
}

func (p *rabbitPublisher) PublishToQueue(ctx context.Context, queueName string, correlationID string, body any) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("failed to marshal body: %w", err)
	}

	headers := injectContextHeaders(ctx)

	return p.ch.PublishWithContext(ctx,
		"",        // Default exchange
		queueName, // Routing Key = Queue Name
		false,
		false,
		amqp.Publishing{
			ContentType:   "application/json",
			Headers:       headers,
			CorrelationId: correlationID,
			Body:          data,
		},
	)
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
	if err := p.conn.CloseDeadline(time.Now().Add(closeTimeout)); !errors.Is(err, amqp.ErrClosed) {
		return err
	}
	return nil
}
