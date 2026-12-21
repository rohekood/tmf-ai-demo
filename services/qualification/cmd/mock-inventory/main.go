package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	amqp "github.com/rabbitmq/amqp091-go"
	"tmf/pkg/rabbitmq"
	"tmf/services/qualification/internal/infrastructure/amqpconn"
)

// Seams for tests: the process exit and the broker dialer.
var (
	osExit = os.Exit
	dial   = amqpconn.Dial
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Getenv); err != nil {
		slog.Error("Fatal error", "error", err)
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

	go serveInventory(ch, msgs, logger)

	// Handle Inventory Reservation (Order Domain)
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

	msgsOrder, err := ch.Consume(qOrder.Name, "", false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume order queue: %w", err)
	}

	go serveReservations(ch, exchangeOrder, msgsOrder, logger)

	<-ctx.Done()
	return nil
}

// serveInventory answers resource-capacity RPC queries until msgs is closed.
func serveInventory(ch amqpconn.Channel, msgs <-chan amqp.Delivery, logger *slog.Logger) {
	for d := range msgs {
		response := map[string]any{
			"free": 100, // Return 100 ports available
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

// serveReservations answers reserve commands with a reserved event until msgs is closed.
func serveReservations(ch amqpconn.Channel, exchangeOrder string, msgsOrder <-chan amqp.Delivery, logger *slog.Logger) {
	for d := range msgsOrder {
		logger.Info("Received Inventory Reserve Command", "routing_key", d.RoutingKey)

		var req struct {
			SagaID string `json:"sagaId"`
		}
		_ = json.Unmarshal(d.Body, &req)

		// Always succeed
		resp := map[string]string{
			"orderId": req.SagaID,
		}
		body, _ := json.Marshal(resp)

		err := ch.PublishWithContext(context.Background(),
			exchangeOrder,
			rabbitmq.EvtInventoryResourceReserved,
			false,
			false,
			amqp.Publishing{
				ContentType: "application/json",
				Body:        body,
			})

		if err != nil {
			logger.Error("Failed to publish reservation event", "error", err)
		}
		if err := d.Ack(false); err != nil {
			logger.Error("Failed to Ack order command", "error", err)
		}
	}
}
