// Package amqpconn narrows the amqp091 connection and channel to the calls the
// qualification mock services use, so their run loops can be tested without a
// broker.
package amqpconn

import (
	"context"

	amqp "github.com/rabbitmq/amqp091-go"
	"tmf/pkg/rabbitmq"
)

// Channel is the subset of *amqp.Channel the mock services use.
type Channel interface {
	ExchangeDeclare(name, kind string, durable, autoDelete, internal, noWait bool, args amqp.Table) error
	QueueDeclare(name string, durable, autoDelete, exclusive, noWait bool, args amqp.Table) (amqp.Queue, error)
	QueueBind(name, key, exchange string, noWait bool, args amqp.Table) error
	Consume(queue, consumer string, autoAck, exclusive, noLocal, noWait bool, args amqp.Table) (<-chan amqp.Delivery, error)
	PublishWithContext(ctx context.Context, exchange, key string, mandatory, immediate bool, msg amqp.Publishing) error
	Close() error
}

// Connection is the subset of *amqp.Connection the mock services use.
type Connection interface {
	Channel() (Channel, error)
	Close() error
}

type connection struct{ *amqp.Connection }

// Channel opens a channel on the underlying connection.
func (c connection) Channel() (Channel, error) {
	ch, err := c.Connection.Channel()
	if err != nil {
		return nil, err
	}
	return ch, nil
}

// Dial connects to the broker at url.
func Dial(url string) (Connection, error) {
	conn, err := amqp.Dial(url)
	if err != nil {
		return nil, err
	}
	return connection{conn}, nil
}

// DialNamed is Dial with the connection_name client property set, the label the RabbitMQ
// management UI lists, so the mock's connection can be told apart from others. It delegates to
// pkg/rabbitmq.DialNamed, the one implementation, and wraps the result in the narrowed Connection.
func DialNamed(url, name string) (Connection, error) {
	conn, err := rabbitmq.DialNamed(url, name)
	if err != nil {
		return nil, err
	}
	return connection{conn}, nil
}
