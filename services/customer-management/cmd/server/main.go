package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/customer-management/internal/infrastructure/postgres"
	infraRabbit "tmf/services/customer-management/internal/infrastructure/rabbitmq"
	"tmf/services/customer-management/internal/infrastructure/telemetry"
	transportHttp "tmf/services/customer-management/internal/transport/http"
	transportRabbit "tmf/services/customer-management/internal/transport/rabbitmq"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"

	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var (
	osExit = os.Exit
	// initTracer is a variable so tests can simulate telemetry failures.
	initTracer = telemetry.InitTracer
	// outboxStopTimeout bounds how long run waits for the outbox worker goroutine on exit;
	// a variable so tests can shorten it.
	outboxStopTimeout = 5 * time.Second
	// shutdownSettle is the pause at the end of run that lets background goroutines finish
	// logging before the process exits; a variable so tests can skip the wait.
	shutdownSettle = 1 * time.Second
	// closeConn closes the shared RabbitMQ connection; a variable so tests can make it fail.
	closeConn = func(c *amqp.Connection) error { return c.Close() }
)

func main() {
	// Initialize structured logging
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	// Create a context that listens for the interrupt signal from the OS.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, getEnv,
		func(dsn string) (*gorm.DB, error) { return gorm.Open(gormPostgres.Open(dsn), &gorm.Config{}) },
		amqp.Dial,
		runMigrations,
		rabbitmq.NewPublisherWithConnection,
		transportRabbit.NewListener,
		func(conn *amqp.Connection) (rabbitmq.Consumer, error) {
			return rabbitmq.NewConsumerWithConnection(conn, "customer.events", "customer_rpc_queue", rabbitmq.WithMessageTimeout(30*time.Second))
		},
		logger); err != nil {
		slog.Error("service exited with error", "error", err)
		osExit(1)
	}
}

func run(ctx context.Context,
	getEnvFn func(string, string) string,
	dbDialFn func(string) (*gorm.DB, error),
	rabbitDialFn func(string) (*amqp.Connection, error),
	runMigrationsFn func(string) error,
	newPublisherFn func(*amqp.Connection) (rabbitmq.Publisher, error),
	newListenerFn func(*amqp.Connection) (*transportRabbit.Listener, error),
	newRpcConsumerFn func(*amqp.Connection) (rabbitmq.Consumer, error),
	logger *slog.Logger) error {
	slog.Info("starting customer management service")

	// Initialize OpenTelemetry
	shutdown, err := initTracer("customer-management")
	if err != nil {
		slog.Error("failed to initialize tracer", "error", err)
	} else {
		defer func() {
			if err := shutdown(context.Background()); err != nil {
				slog.Error("Failed to shutdown trace provider", "error", err)
			}
		}()
	}

	// Configuration (using defaults or env vars)
	dbURL := getEnvFn("POSTGRES_URL", "postgres://postgres:password@localhost:5432/tmf_customer_db?sslmode=disable")
	rabbitURL := getEnvFn("RABBITMQ_URL", "amqp://guest:guest@localhost:5672/")

	// 1. Database Migrations
	if err := runMigrationsFn(dbURL); err != nil {
		return err
	}

	// 2. Database Connection
	db, err := dbDialFn(dbURL)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	repo := postgres.NewCustomerRepository(db)
	tm := postgres.NewTransactionManager(db)
	outboxRepo := postgres.NewOutboxRepository(db)
	eventPublisher := postgres.NewOutboxPublisher(outboxRepo)

	// 3. RabbitMQ Connection
	conn, err := rabbitDialFn(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}
	defer func() {
		if conn != nil {
			defer func() { _ = recover() }() // Catch amqp091-go panics on empty structs
			// The publisher shares this connection and closes it on a clean stop, so an
			// already-closed connection is expected and not an error.
			if err := closeConn(conn); err != nil && !errors.Is(err, amqp.ErrClosed) {
				slog.Error("Failed to close RabbitMQ connection", "error", err)
			}
		}
	}()

	publisher, err := newPublisherFn(conn)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() {
		if err := publisher.Close(); err != nil {
			slog.Error("Failed to close publisher", "error", err)
		}
	}()

	outboxWorker := postgres.NewOutboxWorker(outboxRepo, publisher, slog.Default())

	// 4. Handlers & Listener
	handlers := transportRabbit.NewHandlers(repo, publisher, tm, eventPublisher)

	// Wire party checker for onboarding validation.
	partyRPCClient, err := rabbitmq.NewRPCClient(rabbitURL)
	if err != nil {
		slog.Warn("failed to create party RPC client, onboarding party check disabled", "error", err)
	} else {
		handlers.WithPartyChecker(infraRabbit.NewPartyCheckerRPC(partyRPCClient))
	}

	listener, err := newListenerFn(conn)
	if err != nil {
		return fmt.Errorf("failed to create listener: %w", err)
	}

	// 4.1 Initialize RPC Handler for pricing queries
	rpcHandler := transportRabbit.NewRPCHandler(repo, publisher, logger)

	// 4.2 Create RPC consumer
	rpcConsumer, err := newRpcConsumerFn(conn)
	if err != nil {
		return fmt.Errorf("failed to create RPC consumer: %w", err)
	}

	// 4.3 Bind RPC handlers
	if err := rpcHandler.BindRPCHandlers(rpcConsumer); err != nil {
		return fmt.Errorf("failed to bind RPC handlers: %w", err)
	}

	// 5. Start Service
	// Create another cancellable context for internal workers tied to the run lifecycle
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer workerCancel()

	// run must not return before the outbox worker goroutine has logged its stop and
	// exited: main exits right after run, which would cut the goroutine (and its log
	// line) off.
	outboxDone := make(chan struct{})
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(workerCtx)
	}()
	defer func() {
		workerCancel()
		// A publish stalled in a TCP write ignores the context and would hang shutdown
		// until the orchestrator SIGKILLs the process, so the wait is bounded.
		select {
		case <-outboxDone:
		case <-time.After(outboxStopTimeout):
			slog.Error("Timed out waiting for outbox worker to stop", "timeout", outboxStopTimeout)
		}
	}()
	defer outboxWorker.Stop()

	// A listener that stops with an error (broker closed its connection or channel) leaves
	// the service unable to serve commands while /health may still be UP (a channel-only
	// closure keeps the connection open), so it is reported to run, which then exits with
	// the error and lets the orchestrator restart the process.
	listenerErr := make(chan error, 1)
	go func() {
		if conn != nil && listener != nil {
			if err := listener.Start(workerCtx, handlers); err != nil {
				slog.Error("listener stopped", "error", err)
				listenerErr <- err
			}
		}
	}()

	// 6. Start Health Check Server
	healthHandler := transportHttp.NewHealthHandler(db, conn)
	metricsHandler := transportHttp.MetricsHandler()

	mux := http.NewServeMux()
	mux.Handle("/health", healthHandler)
	mux.Handle("/metrics", metricsHandler)

	port := getEnvFn("HTTP_PORT", "8081")
	srv := &http.Server{
		Addr:    ":" + port,
		Handler: mux,
	}

	go func() {
		slog.Info("starting health check server", "addr", ":"+port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("health check server failed", "error", err)
			if workerCancel != nil {
				workerCancel()
			}
		}
	}()

	// Wait for a termination signal or for the listener to fail.
	var runErr error
	select {
	case <-ctx.Done():
	case err := <-listenerErr:
		runErr = fmt.Errorf("listener stopped: %w", err)
	}

	slog.Info("Shutting down Customer Management service...")
	if workerCancel != nil {
		workerCancel() // Cancel background listeners
	}

	// Shutdown HTTP Server
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("Health check server forced to shutdown", "error", err)
	}

	time.Sleep(shutdownSettle)
	return runErr
}

func runMigrations(dbURL string) error {
	m, err := migrate.New(
		"file://internal/infrastructure/postgres/migrations",
		dbURL,
	)
	if err != nil {
		return fmt.Errorf("failed to create migration instance: %w", err)
	}

	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return fmt.Errorf("failed to run migrations: %w", err)
	}
	slog.Info("Migrations completed successfully.")
	return nil
}

func getEnv(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}
