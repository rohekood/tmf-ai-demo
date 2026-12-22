package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/rabbitmq"
)

const (
	defaultRabbitMQURL = "amqp://guest:guest@localhost:5672/"
	orderExchange      = "ex.domain.order"
	billingQueue       = "q.mock.billing"
	// declineThreshold is the amount above which a payment is declined.
	declineThreshold = 1000
)

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-mock-billing"
	publisherConnectionName = "tmf-mock-billing-publisher"
)

// Seams for tests: the process exit and the RabbitMQ constructors.
var (
	osExit     = os.Exit
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newConsumerFunc  = rabbitmq.NewConsumerWithConnection
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	url := os.Getenv("RABBITMQ_URL")
	if url == "" {
		url = defaultRabbitMQURL
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, url, logger)
	stop()
	if err != nil {
		logger.Error("Mock Billing failed", "error", err)
		osExit(1)
	}
}

// run consumes payment authorize commands and answers with an authorized or
// declined event until ctx is cancelled. Resources are always closed on return.
func run(ctx context.Context, url string, logger *slog.Logger) error {
	publisher, err := newPublisher(url)
	if err != nil {
		return fmt.Errorf("create publisher: %w", err)
	}
	defer func() {
		if err := publisher.Close(); err != nil {
			logger.Error("Failed to close publisher", "error", err)
		}
	}()
	if err := publisher.DeclareTopicExchange(orderExchange, true, false, false, false); err != nil {
		return fmt.Errorf("declare exchange: %w", err)
	}

	// The consumer runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes (the publisher redials by itself). The
	// supervisor builds the consumer on the first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		consumer, err := newConsumerFunc(conn, orderExchange, billingQueue)
		if err != nil {
			return nil, fmt.Errorf("create consumer: %w", err)
		}
		stop := func() {
			if err := consumer.Close(); err != nil {
				logger.Error("Failed to close consumer", "error", err)
			}
		}
		if err := consumer.Subscribe(rabbitmq.CmdPaymentTransactionAuthorize, paymentHandler(publisher, logger)); err != nil {
			stop()
			return nil, fmt.Errorf("subscribe: %w", err)
		}
		return stop, nil
	}
	conn, err := dialRabbit(url)
	if err != nil {
		return fmt.Errorf("connect to RabbitMQ: %w", err)
	}
	sup, err := rabbitmq.Supervise(conn, func() (*amqp.Connection, error) { return dialRabbit(url) }, setup,
		rabbitmq.WithSuperviseRetryDelay(rabbitRetryDelay))
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() { _ = sup.Close() }()

	logger.Info("Mock Billing Started")
	<-ctx.Done()
	return nil
}

// paymentHandler decides the payment outcome: amounts above declineThreshold
// are declined, everything else is authorized.
func paymentHandler(publisher rabbitmq.Publisher, logger *slog.Logger) rabbitmq.ConsumerHandler {
	return func(ctx context.Context, payload []byte) error {
		var cmd struct {
			SagaID string  `json:"sagaId"`
			Amount float64 `json:"amount"`
		}
		if err := json.Unmarshal(payload, &cmd); err != nil {
			return err
		}

		topic := rabbitmq.EvtPaymentTransactionAuthorized
		if cmd.Amount > declineThreshold {
			topic = rabbitmq.EvtPaymentTransactionDeclined
		}

		logger.Info("Processing Payment", "sagaId", cmd.SagaID, "amount", cmd.Amount, "outcome", topic)

		return publisher.Publish(ctx, orderExchange, topic, map[string]string{"sagaId": cmd.SagaID})
	}
}
