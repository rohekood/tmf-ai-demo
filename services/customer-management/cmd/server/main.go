package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/envconfig"
	"tmf/pkg/httpport"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/customer-management/internal/infrastructure/postgres"
	infraRabbit "tmf/services/customer-management/internal/infrastructure/rabbitmq"
	"tmf/services/customer-management/internal/infrastructure/telemetry"
	"tmf/services/customer-management/internal/privacy"
	transportHttp "tmf/services/customer-management/internal/transport/http"
	transportRabbit "tmf/services/customer-management/internal/transport/rabbitmq"
	"tmf/services/customer-management/internal/wiring"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/prometheus/client_golang/prometheus"
	amqp "github.com/rabbitmq/amqp091-go"

	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var (
	// listenHTTP binds the health and metrics server; tests wrap it to learn the port the kernel
	// assigned, instead of probing for a free port and racing other processes for it.
	listenHTTP = net.Listen
	osExit     = os.Exit
	// initTracer is a variable so tests can simulate telemetry failures.
	initTracer = telemetry.InitTracer
	// outboxStopTimeout bounds how long run waits for the outbox worker goroutine on exit;
	// a variable so tests can shorten it.
	outboxStopTimeout = 5 * time.Second
	// shutdownSettle is the pause at the end of run that lets background goroutines finish
	// logging before the process exits; a variable so tests can skip the wait.
	shutdownSettle = 1 * time.Second
	// rabbitRetryDelay is the pause between attempts to re-establish a lost broker connection;
	// a variable so tests can shorten it.
	rabbitRetryDelay = 2 * time.Second
	// newConsumerFunc builds the consumers; a variable so tests can record the queues consumed.
	newConsumerFunc = rabbitmq.NewConsumerWithConnection
	// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test
	// can observe it. outboxPruneInterval is how often it looks, a variable so a test can
	// shorten it.
	runOutboxPruner     = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	outboxPruneInterval = time.Hour
)

// defaultOutboxRetention is how long a published outbox row is kept (for diagnosis and replay)
// unless CUSTOMER_MANAGEMENT_OUTBOX_RETENTION says otherwise.
const defaultOutboxRetention = 7 * 24 * time.Hour

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-customer-management"
	publisherConnectionName = "tmf-customer-management-publisher"
	partyRPCConnectionName  = "tmf-customer-management-party-rpc"
)

// commandListener is what runs the command consumer: a *transportRabbit.Listener in production.
type commandListener interface {
	Start(ctx context.Context, handlers *transportRabbit.Handlers) error
}

// errListenerStopped is reported when the command listener returns nil while its context is live:
// the service would keep running with no command consumer.
var errListenerStopped = errors.New("listener stopped unexpectedly without an error")

func main() {
	// Initialize structured logging
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	// Create a context that listens for the interrupt signal from the OS.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, getEnv,
		dialDB,
		func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) },
		runMigrations,
		func(url string) (rabbitmq.Publisher, error) {
			return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
		},
		func(conn *amqp.Connection) (commandListener, error) { return transportRabbit.NewListener(conn) },
		newRPCConsumer,
		logger); err != nil {
		slog.Error("service exited with error", "error", err)
		osExit(1)
	}
}

// dialDB opens the database and bounds its connection pool from the DB_* environment
// (pkg/dbpool).
func dialDB(dsn string) (*gorm.DB, error) {
	return gormpool.Open(gormPostgres.Open(dsn), os.Getenv)
}

// newRPCConsumer builds the consumer of the customer RPC queue on the supervised connection.
func newRPCConsumer(conn *amqp.Connection) (rabbitmq.Consumer, error) {
	return newConsumerFunc(conn, "customer.events", "customer_rpc_queue", rabbitmq.WithMessageTimeout(30*time.Second))
}

// httpPort returns the health server's port: HTTP_PORT, or 8081 when unset or empty (a chart that
// templates an empty value means "use the default", as in every service). It must be an
// integer in 1-65535: 0 would let the kernel pick a port nothing can probe, and a non-numeric
// value only fails at bind time. Tests that need a kernel-assigned port rewrite the address in
// the listenHTTP seam; the configuration never admits 0.
func httpPort(getEnvFn func(string, string) string) (string, error) {
	return httpport.Resolve(getEnvFn("HTTP_PORT", "8081"), "8081")
}

func run(ctx context.Context,
	getEnvFn func(string, string) string,
	dbDialFn func(string) (*gorm.DB, error),
	rabbitDialFn func(string) (*amqp.Connection, error),
	runMigrationsFn func(string) error,
	newPublisherFn func(url string) (rabbitmq.Publisher, error),
	newListenerFn func(*amqp.Connection) (commandListener, error),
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
	port, err := httpPort(getEnvFn)
	if err != nil {
		return err
	}
	retention, err := envconfig.PositiveDuration("CUSTOMER_MANAGEMENT_OUTBOX_RETENTION", getEnvFn("CUSTOMER_MANAGEMENT_OUTBOX_RETENTION", ""), defaultOutboxRetention, "168h")
	if err != nil {
		return err
	}

	// The erasure keys, the journal credentials and the expected services: the service does not start
	// without them (PERSONAL_DATA.md 4.5, 4.10, 4.11).
	erasureCfg, err := loadErasureSettings(getEnvFn)
	if err != nil {
		return err
	}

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
	erasure := wiring.NewErasure(db, erasureCfg.keys, erasureCfg.journal, erasureCfg.expected, retention)
	erasures, erasureStore := erasure.Service, erasure.Store
	// The gauges read the ledger at scrape time; a second run in one process (tests) replaces them.
	erasureCollector := privacy.NewCollector(erasureStore, privacy.DefaultReportAfter)
	if err := prometheus.Register(erasureCollector); err != nil {
		slog.Warn("could not register the erasure gauges", "error", err)
	} else {
		defer prometheus.Unregister(erasureCollector)
	}

	// 3. RabbitMQ: the first connection is dialled here so a broker that is down at startup fails
	// the process; after that the supervisor owns it (step 4.2).
	conn, err := rabbitDialFn(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}

	// The publisher dials and redials its own connection, so outbox publishes and RPC replies
	// resume after a broker connection loss (a publisher on the shared connection cannot).
	publisher, err := newPublisherFn(rabbitURL)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() {
		if err := publisher.Close(); err != nil {
			slog.Error("Failed to close publisher", "error", err)
		}
	}()

	outboxWorker := postgres.NewOutboxWorker(outboxRepo, publisher, slog.Default())

	// 4. Handlers & Listener
	handlers := transportRabbit.NewHandlers(repo, publisher, tm, eventPublisher).WithEraser(erasures)

	// Wire party checker for onboarding validation.
	partyRPCClient, err := rabbitmq.NewRPCClient(rabbitURL, rabbitmq.WithConnectionName(partyRPCConnectionName), rabbitmq.WithLogger(logger))
	if err != nil {
		slog.Warn("failed to create party RPC client, onboarding party check disabled", "error", err)
	} else {
		defer func() { _ = partyRPCClient.Close() }()
		handlers.WithPartyChecker(infraRabbit.NewPartyCheckerRPC(partyRPCClient))
	}

	// 4.1 Initialize RPC Handler for pricing queries
	rpcHandler := transportRabbit.NewRPCHandler(repo, publisher, logger,
		transportRabbit.WithContactToken(getEnvFn("CUSTOMER_CONTACT_QUERY_TOKEN", "")))

	// 4.2 Everything that consumes runs on the broker connection and dies with it: the command
	// listener and the RPC consumer. The supervisor builds them on the first connection and
	// rebuilds them on every reconnect, so the service keeps consuming after a connection loss.
	// A listener that stops on a healthy connection (missing topology) is reported through
	// sup.Err, which ends run with the error so the orchestrator restarts the process.
	setup := func(ctx context.Context, conn *amqp.Connection, fail func(error)) (func(), error) {
		rpcConsumer, err := newRpcConsumerFn(conn)
		if err != nil {
			return nil, fmt.Errorf("failed to create RPC consumer: %w", err)
		}
		if err := rpcHandler.BindRPCHandlers(rpcConsumer); err != nil {
			_ = rpcConsumer.Close()
			return nil, fmt.Errorf("failed to bind RPC handlers: %w", err)
		}
		confirmations, err := newConfirmationConsumer(conn, erasures.ConfirmationHandler())
		if err != nil {
			_ = rpcConsumer.Close()
			return nil, fmt.Errorf("failed to create erasure confirmation consumer: %w", err)
		}
		// The listener is created last, after every step that can fail, so a failed setup never
		// drops one (it has no Close). Only the RPC consumer needs releasing then.
		listener, err := newListenerFn(conn)
		if err != nil {
			_ = confirmations.Close()
			_ = rpcConsumer.Close()
			return nil, fmt.Errorf("failed to create listener: %w", err)
		}
		if listener != nil {
			go func() {
				err := listener.Start(ctx, handlers)
				if ctx.Err() != nil {
					return // stopping: the connection was lost or the service is shutting down
				}
				if err == nil {
					err = errListenerStopped
				}
				slog.Error("listener stopped", "error", err)
				fail(err)
			}()
		}
		return func() {
			_ = confirmations.Close()
			_ = rpcConsumer.Close()
		}, nil
	}
	sup, err := rabbitmq.Supervise(conn, func() (*amqp.Connection, error) { return rabbitDialFn(rabbitURL) }, setup,
		rabbitmq.WithSuperviseRetryDelay(rabbitRetryDelay))
	if err != nil {
		_ = conn.Close()
		return err
	}
	// Closes the current connection (the publisher closes its own).
	defer func() { _ = sup.Close() }()

	// 5. Start Service
	// Create another cancellable context for internal workers tied to the run lifecycle
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer workerCancel()

	// run must not return before the outbox worker goroutine has logged its stop and
	// exited: main exits right after run, which would cut the goroutine (and its log
	// line) off.
	outboxDone, prunerDone, erasureDone, ledgerDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(workerCtx)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(workerCtx, outbox.NewPruner(outboxRepo, retention, outboxPruneInterval))
	}()
	// The durable retry of the erasure requests (journal append and delete), independent of the callers.
	go func() {
		defer close(erasureDone)
		erasures.Worker(workerCtx, erasureCfg.retryInterval)
	}()
	go func() {
		defer close(ledgerDone)
		erasures.LedgerPruner(workerCtx, erasureCfg.ledgerRetention, ledgerPruneInterval)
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
		// The pruner's only blocking call is a statement bound to workerCtx, so it ends at once.
		<-prunerDone
		<-erasureDone
		<-ledgerDone
	}()
	defer outboxWorker.Stop()

	// 6. Start Health Check Server
	healthHandler := transportHttp.NewSupervisedHealthHandler(db, sup.Conn)
	metricsHandler := transportHttp.MetricsHandler()

	mux := http.NewServeMux()
	mux.Handle("/health", healthHandler)
	mux.Handle("/metrics", metricsHandler)

	srv := &http.Server{
		Addr:    ":" + port,
		Handler: mux,
	}

	// The bind happens here, on run's own goroutine, not in the goroutine below: run can return
	// (a listener that fails at once) before that goroutine is scheduled, and a late read of the
	// package-level listenHTTP seam would race with a test restoring it.
	ln, listenErr := listenHTTP("tcp", srv.Addr)
	go func() {
		slog.Info("starting health check server", "addr", ":"+port)
		err := listenErr
		if err == nil {
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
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
	case err := <-sup.Err():
		runErr = fmt.Errorf("listener stopped: %w", err)
	}

	slog.Info("Shutting down Customer Management service...")
	if workerCancel != nil {
		workerCancel() // Cancel background workers
	}
	_ = sup.Close() // stop consuming before the HTTP server drains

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
