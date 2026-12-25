// Package peerguard keeps the service from answering the geography query next to another GIS
// provider. mock-gis binds its own queue to the same routing key, so with both running every
// query is copied to both and whichever reply arrives first wins: with different footprints the
// answer is nondeterministic. The guard asks the broker whether the other provider's queue has a
// consumer.
package peerguard

import (
	"context"
	"errors"
	"fmt"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// ErrPeerActive means another GIS provider is consuming the geography query.
var ErrPeerActive = errors.New("another GIS provider is answering query.gis.geography.check")

// notFound is the AMQP reply code of a queue that does not exist.
const notFound = 404

// Consumers returns how many consumers queue has; a queue that does not exist has none. It uses
// a channel of its own, because the broker closes the channel that asks about a missing queue.
func Consumers(conn *amqp.Connection, queue string) (int, error) {
	ch, err := conn.Channel()
	if err != nil {
		return 0, fmt.Errorf("failed to open channel: %w", err)
	}
	defer func() { _ = ch.Close() }()
	q, err := ch.QueueDeclarePassive(queue, false, false, false, false, nil)
	var amqpErr *amqp.Error
	if errors.As(err, &amqpErr) && amqpErr.Code == notFound {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to inspect queue %s: %w", queue, err)
	}
	return q.Consumers, nil
}

// Check returns ErrPeerActive (wrapped with the queue) when queue has a consumer.
func Check(conn *amqp.Connection, queue string) error {
	n, err := Consumers(conn, queue)
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%w: queue %s has %d consumer(s)", ErrPeerActive, queue, n)
	}
	return nil
}

// Watch checks every interval until ctx ends and calls onConflict, once, with ErrPeerActive when
// the peer shows up. A check that cannot reach the broker (it is reconnecting) is not a conflict
// and is retried at the next tick. conn is read at every tick, so a reconnect is followed.
func Watch(ctx context.Context, conn func() *amqp.Connection, queue string, interval time.Duration, onConflict func(error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := Check(conn(), queue); errors.Is(err, ErrPeerActive) {
				onConflict(err)
				return
			}
		}
	}
}
