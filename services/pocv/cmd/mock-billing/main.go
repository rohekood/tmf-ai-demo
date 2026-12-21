package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"tmf/pkg/rabbitmq"
)

const (
	defaultRabbitMQURL = "amqp://guest:guest@localhost:5672/"
	orderExchange      = "ex.domain.order"
	billingQueue       = "q.mock.billing"
	// declineThreshold is the amount above which a payment is declined.
	declineThreshold = 1000
)

// Seams for tests: the process exit and the RabbitMQ constructors.
var (
	osExit          = os.Exit
	newConsumerFunc = rabbitmq.NewConsumer
	newPublisher    = rabbitmq.NewPublisher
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
	consumer, err := newConsumerFunc(url, orderExchange, billingQueue)
	if err != nil {
		return fmt.Errorf("create consumer: %w", err)
	}
	defer func() {
		if err := consumer.Close(); err != nil {
			logger.Error("Failed to close consumer", "error", err)
		}
	}()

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

	if err := consumer.Subscribe(rabbitmq.CmdPaymentTransactionAuthorize, paymentHandler(publisher, logger)); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}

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
