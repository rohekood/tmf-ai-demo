package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	// Declare the order-domain topology before consuming anything, and start the
	// serving goroutines only once every setup step succeeded: an early return
	// then leaves no consumer running.
	exchangeOrder := "ex.domain.order"
	if err := ch.ExchangeDeclare(exchangeOrder, "topic", true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare order exchange: %w", err)
	}

	qOrder, err := ch.QueueDeclare("q.mock.inventory.order", false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("declare order queue: %w", err)
	}
	if err := ch.QueueBind(qOrder.Name, rabbitmq.CmdInventoryResourceReserve, exchangeOrder, false, nil); err != nil {
		return fmt.Errorf("bind order queue: %w", err)
	}

	// Compensation: the release command shares the order queue, serveReservations
	// tells the two commands apart by routing key.
	if err := ch.QueueBind(qOrder.Name, rabbitmq.CmdInventoryResourceRelease, exchangeOrder, false, nil); err != nil {
		return fmt.Errorf("bind release command: %w", err)
	}

	msgs, err := ch.Consume(q.Name, "", false, false, false, false, nil)
	if err != nil {
		return err
	}

	msgsOrder, err := ch.Consume(qOrder.Name, "", false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume order queue: %w", err)
	}

	logger.Info("Mock Inventory Started. Waiting for RPC queries...")

	// The serve loops end only when their delivery channel closes: the connection or channel
	// was lost (or ctx ended and the deferred Close ran). The mock does not rebuild its
	// topology, it exits so the container restart policy starts a fresh process that dials the
	// broker again.
	lost := make(chan struct{}, 2)
	go func() {
		defer func() { lost <- struct{}{} }()
		serveInventory(ch, msgs, logger)
	}()
	go func() {
		defer func() { lost <- struct{}{} }()
		serveReservations(ch, exchangeOrder, msgsOrder, logger)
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

// serveReservations answers the order-domain commands until msgsOrder is
// closed: a reserve command with a reserved event, a release command (the saga's
// compensation) with a released event. The mock holds no state, so both always succeed: it is the
// checkout's capacity hold and holds nothing. The real per-RFS allocation is requested after checkout
// by Service Ordering from services/resource-allocation (gap-025-resource-allocation-saga);
// replacing this answer is gap-025-checkout-capacity-hold.
func serveReservations(ch amqpconn.Channel, exchangeOrder string, msgsOrder <-chan amqp.Delivery, logger *slog.Logger) {
	for d := range msgsOrder {
		var req struct {
			SagaID string `json:"sagaId"`
		}
		_ = json.Unmarshal(d.Body, &req)

		var (
			topic string
			body  map[string]string
			what  string
		)
		switch d.RoutingKey {
		case rabbitmq.CmdInventoryResourceReserve:
			topic, body, what = rabbitmq.EvtInventoryResourceReserved, map[string]string{"orderId": req.SagaID}, "reservation"
			logger.Info("Received Inventory Reserve Command", "routing_key", d.RoutingKey)
		case rabbitmq.CmdInventoryResourceRelease:
			topic, body, what = rabbitmq.EvtInventoryResourceReleased, map[string]string{"sagaId": req.SagaID}, "release"
			logger.Info("Received Inventory Release Command", "routing_key", d.RoutingKey, "sagaId", req.SagaID)
		default:
			// An extra binding must never trigger a bogus reservation: ack and move on.
			logger.Warn("Ignoring unknown inventory command", "routing_key", d.RoutingKey)
			if err := d.Ack(false); err != nil {
				logger.Error("Failed to Ack order command", "error", err)
			}
			continue
		}
		payload, _ := json.Marshal(body)

		err := ch.PublishWithContext(context.Background(),
			exchangeOrder,
			topic,
			false,
			false,
			amqp.Publishing{
				ContentType: "application/json",
				Body:        payload,
			})

		if err != nil {
			logger.Error("Failed to publish "+what+" event", "error", err)
		}
		if err := d.Ack(false); err != nil {
			logger.Error("Failed to Ack order command", "error", err)
		}
	}
}
