package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"tmf/pkg/rabbitmq"
	"tmf/services/qualification/internal/infrastructure/amqpconn"
)

// errConsumerLost is returned when the broker connection drops under the running mock: the
// process exits non-zero and is restarted by the container runtime.
var errConsumerLost = errors.New("broker connection lost: consumer deliveries ended")

// failPause is how long the process waits before exiting non-zero, so a broker outage does
// not turn the container restart policy into a tight crash loop. It matches the services'
// minimum reconnect backoff.
const failPause = 2 * time.Second

// The checkout's capacity hold (cmd.inventory.resource.reserve and .release on ex.domain.order)
// is no longer answered here: services/resource-allocation answers it from its pools
// (gap-025-checkout-capacity-hold, services/resource-allocation/docs/ARCHITECTURE.md section 10).
// This mock only answers the qualification capacity query until it is answered from the allocation pools
// (gap-025-resource-inventory-followups; services/resource-inventory records assignments, not stock).

// connectionName labels the mock's broker connection in the RabbitMQ management UI.
const connectionName = "tmf-mock-inventory"

// Seams for tests: the process exit, the pause before it, and the broker dialer.
var (
	osExit = os.Exit
	sleep  = time.Sleep
	dial   = func(url string) (amqpconn.Connection, error) { return amqpconn.DialNamed(url, connectionName) }
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Getenv); err != nil {
		slog.Error("Fatal error", "error", err)
		sleep(failPause)
		osExit(1)
	}
}

func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	url := getEnv("RABBITMQ_URL")
	if url == "" {
		url = "amqp://guest:guest@localhost:5672/"
	}

	conn, err := dial(url)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer func() { _ = ch.Close() }()

	// Declare Exchange
	exchange := "ex.domain.market"
	err = ch.ExchangeDeclare(exchange, "topic", true, false, false, false, nil)
	if err != nil {
		return err
	}

	// Declare Queue
	q, err := ch.QueueDeclare(
		"q.mock.inventory.rpc", // name
		false,                  // durable
		false,                  // delete when unused
		false,                  // exclusive
		false,                  // no-wait
		nil,                    // arguments
	)
	if err != nil {
		return err
	}

	// Bind
	err = ch.QueueBind(q.Name, rabbitmq.QueryInventoryResourceCapacity, exchange, false, nil)
	if err != nil {
		return err
	}

	msgs, err := ch.Consume(q.Name, "", false, false, false, false, nil)
	if err != nil {
		return err
	}

	logger.Info("Mock Inventory Started. Waiting for RPC queries...")

	// The serve loop ends only when its delivery channel closes: the connection or channel was
	// lost (or ctx ended and the deferred Close ran). The mock does not rebuild its topology, it
	// exits so the container restart policy starts a fresh process that dials the broker again.
	lost := make(chan struct{}, 1)
	go func() {
		defer func() { lost <- struct{}{} }()
		serveInventory(ch, msgs, logger)
	}()

	select {
	case <-ctx.Done():
		return nil
	case <-lost:
		return errConsumerLost
	}
}

// serveInventory answers resource-capacity RPC queries until msgs is closed.
func serveInventory(ch amqpconn.Channel, msgs <-chan amqp.Delivery, logger *slog.Logger) {
	for d := range msgs {
		response := map[string]any{
			// The shape of docs/interfaces/inventory.json: 100 ports, all free.
			"total":    100,
			"used":     0,
			"reserved": 0,
			"free":     100,
		}
		body, _ := json.Marshal(response)

		err := ch.PublishWithContext(context.Background(),
			"",        // default exchange
			d.ReplyTo, // routing key = reply queue
			false,
			false,
			amqp.Publishing{
				ContentType:   "application/json",
				CorrelationId: d.CorrelationId,
				Body:          body,
			})

		if err != nil {
			logger.Error("Failed to reply", "error", err)
			_ = d.Nack(false, false)
		} else {
			_ = d.Ack(false)
		}
	}
}
