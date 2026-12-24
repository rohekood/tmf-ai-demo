package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/credit-check/internal/adapter/handler"
	"tmf/services/credit-check/internal/adapter/health"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/usecase"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-credit-check"
	publisherConnectionName = "tmf-credit-check-publisher"
)

// The exchange and queue of the credit check command (provisioned in
// scripts/rabbitmq/definitions.json). Callers publish cmd.credit.check.assess to the sales
// exchange with a reply-to queue; the answer goes back on that queue.
const (
	salesExchange = "ex.domain.sales"
	rpcQueue      = "q.credit.rpc"
)

// Seams for tests: the process exit and the RabbitMQ constructors, so run's error paths can be
// exercised without breaking a live broker.
var (
	exit       = os.Exit
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
	newConsumerFunc = rabbitmq.NewConsumerWithConnection
	// listenProbes binds the probe server; tests wrap it to learn the port the kernel assigned.
	listenProbes = health.Listen
)

// defaultHealthPort is the probe server's port unless HTTP_PORT says otherwise; a variable so
// tests can point it at their sentinel port.
var defaultHealthPort = "8080"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Getenv); err != nil {
		slog.Error("Fatal error", "error", err)
		exit(1)
	}
}

func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	// 1. Config. CREDIT_EXEMPT_CUSTOMER_IDS is a comma-separated list of customers approved
	// without scoring. CREDIT_CURRENCY_LIMITS is a JSON object of amount thresholds per currency
	// (domain.ParseCurrencyLimits); EUR has defaults, any currency not listed is refused.
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = "amqp://guest:guest@localhost:5672/"
	}
	// The port must be an integer in 1-65535: 0 would let the kernel pick a port nothing can
	// probe. Tests that need a kernel-assigned port rewrite the address in the listenProbes seam.
	port, err := httpport.Resolve(getEnv("HTTP_PORT"), defaultHealthPort)
	if err != nil {
		return err
	}
	limits, err := domain.ParseCurrencyLimits(getEnv("CREDIT_CURRENCY_LIMITS"))
	if err != nil {
		return fmt.Errorf("invalid CREDIT_CURRENCY_LIMITS: %w", err)
	}
	policy := domain.NewPolicy(strings.Split(getEnv("CREDIT_EXEMPT_CUSTOMER_IDS"), ","), limits)

	// 2. Infrastructure (RabbitMQ): the publisher carries the replies.
	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	// 3. Layers
	h := handler.NewCreditHandler(usecase.NewAssessCredit(policy, logger), pub, logger)

	// 4. Listener. It runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds it on the first
	// connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, salesExchange, rpcQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", rpcQueue, err)
		}
		if err := h.Bind(c); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s: %w", rpcQueue, err)
		}
		return func() { _ = c.Close() }, nil
	}
	conn, err := dialRabbit(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}
	sup, err := rabbitmq.Supervise(conn, func() (*amqp.Connection, error) { return dialRabbit(rabbitURL) }, setup,
		rabbitmq.WithSuperviseRetryDelay(rabbitRetryDelay))
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() { _ = sup.Close() }()

	// Probe server: /healthz is liveness (no dependencies), /readyz and /health report the
	// supervisor's current broker connection.
	probes, err := listenProbes(":"+port, health.New(sup.Conn).Handler())
	if err != nil {
		return fmt.Errorf("failed to start health server: %w", err)
	}
	defer probes.Close()

	slog.Info("Credit Check Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
