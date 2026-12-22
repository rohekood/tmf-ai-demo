package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/adapter/handler"
	"tmf/services/pocv/internal/adapter/repository"
	"tmf/services/pocv/internal/adapter/rpc"
	"tmf/services/pocv/internal/adapter/worker"
	pgmigrations "tmf/services/pocv/internal/infrastructure/postgres"
	"tmf/services/pocv/internal/usecase"

	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Constructors of the RabbitMQ components that can fail after the publisher is
// up; variables so tests can drive those error paths.
var (
	newRPCClient = rabbitmq.NewRPCClient
	newConsumer  = rabbitmq.NewConsumer
)

// Config holds all connection configuration for the application.
type Config struct {
	DatabaseURL string // postgres:// URL (golang-migrate needs the URL form)
	RabbitMQURL string
	Exchange    string
	QueueName   string
	// SagaTimeout is how long a saga may wait for a provider reply before the
	// TimeoutMonitor times it out; TimeoutInterval is how often it looks.
	SagaTimeout     time.Duration
	TimeoutInterval time.Duration
	// CompensationMaxAttempts is how many times the monitor re-sends the inventory
	// release of a COMPENSATING saga before it marks the saga FAILED.
	CompensationMaxAttempts int
}

// DefaultConfig returns a Config with default local values.
func DefaultConfig() Config {
	return Config{
		DatabaseURL: "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable",
		RabbitMQURL: "amqp://guest:guest@localhost:5672/",
		Exchange:    "ex.domain.order",
		QueueName:   "q.pocv.saga",

		SagaTimeout:     usecase.DefaultSagaTimeout,
		TimeoutInterval: usecase.DefaultTimeoutInterval,

		CompensationMaxAttempts: usecase.DefaultCompensationMaxAttempts,
	}
}

// Run wires up all application components and runs until ctx is cancelled.
// Returns an error if any component fails to initialize.
func Run(ctx context.Context, cfg Config) error {
	db, err := gorm.Open(gormPostgres.Open(cfg.DatabaseURL), &gorm.Config{})
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}

	// Database schema: SQL migrations (golang-migrate), never gorm AutoMigrate.
	if err := pgmigrations.Migrate(cfg.DatabaseURL); err != nil {
		return fmt.Errorf("failed to run migrations: %w", err)
	}

	// RabbitMQ Publisher
	rmqPub, err := rabbitmq.NewPublisher(cfg.RabbitMQURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = rmqPub.Close() }()

	// RPC Client
	rpcClient, err := newRPCClient(cfg.RabbitMQURL, rabbitmq.WithExchange("ex.domain.commerce"), rabbitmq.WithReplyQueue(rabbitmq.DirectReplyToQueue))
	if err != nil {
		return fmt.Errorf("failed to create RPC client: %w", err)
	}
	defer func() { _ = rpcClient.Close() }()

	// Application layers
	repo := repository.NewSagaRepository(db)
	cartClient := rpc.NewCartClient(rpcClient)
	uc := usecase.NewSagaUseCase(repo, cartClient)
	h := handler.NewRabbitMQHandler(uc, rmqPub)
	rpcHandler := handler.NewRPCHandler(uc, rmqPub, slog.Default())

	// Outbox Worker
	outboxWorker := worker.NewOutboxWorker(db, rmqPub, cfg.Exchange)
	go outboxWorker.Start(ctx)

	// Saga timeout monitor: stops with ctx, and Run waits for it before returning
	// so no tick is left running against a closed publisher or database.
	monitor := usecase.NewTimeoutMonitor(repo, cfg.SagaTimeout, cfg.TimeoutInterval, time.Now,
		usecase.WithCompensationMaxAttempts(cfg.CompensationMaxAttempts))
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		monitor.Run(ctx)
	}()
	defer func() { <-monitorDone }()

	// Consumer
	consumer, err := newConsumer(cfg.RabbitMQURL, cfg.Exchange, cfg.QueueName, rabbitmq.WithMessageTimeout(30*time.Second))
	if err != nil {
		return fmt.Errorf("failed to create consumer: %w", err)
	}
	defer func() { _ = consumer.Close() }()

	if err := consumer.Subscribe("#", h.HandleSagaEvent); err != nil {
		return fmt.Errorf("failed to subscribe: %w", err)
	}

	// RPC Consumer for queries
	rpcConsumer, err := newConsumer(cfg.RabbitMQURL, cfg.Exchange, "q.pocv.rpc", rabbitmq.WithMessageTimeout(30*time.Second))
	if err != nil {
		return fmt.Errorf("failed to create rpc consumer: %w", err)
	}
	defer func() { _ = rpcConsumer.Close() }()

	if err := rpcHandler.BindRPCHandlers(rpcConsumer); err != nil {
		return fmt.Errorf("failed to bind rpc handlers: %w", err)
	}

	slog.Info("POCV Service Started")
	<-ctx.Done()
	slog.Info("POCV Service stopped")
	return nil
}
