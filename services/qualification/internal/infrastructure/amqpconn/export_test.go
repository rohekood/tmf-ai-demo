package amqpconn

import amqp "github.com/rabbitmq/amqp091-go"

// Underlying exposes the wrapped amqp connection to the tests.
func Underlying(c Connection) *amqp.Connection { return c.(connection).Connection }
