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

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/erasure"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/party-management/internal/config"
	"tmf/services/party-management/internal/infrastructure/attachmentstore"
	infraPostgres "tmf/services/party-management/internal/infrastructure/postgres"
	infraRabbit "tmf/services/party-management/internal/infrastructure/rabbitmq"
	"tmf/services/party-management/internal/infrastructure/telemetry"
	transportHttp "tmf/services/party-management/internal/transport/http"
	rabbitTransport "tmf/services/party-management/internal/transport/rabbitmq"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Seams replaced by tests: process exit, tracer setup and the migrations location
// (relative to the service's working directory, which is where the image runs it).
var (
	exitFn        = os.Exit
	initTracerFn  = telemetry.InitTracer
	migrationsURL = "file://internal/infrastructure/postgres/migrations"
	newRPCClient  = rabbitmq.NewRPCClient
	// listenHTTP binds the health and metrics server; tests wrap it to learn the port the kernel
	// assigned, instead of probing for a free port and racing other processes for it.
	listenHTTP = net.Listen
	// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test
	// can observe it. outboxPruneInterval is how often it looks, a variable so a test can
	// shorten it.
	runOutboxPruner     = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	outboxPruneInterval = time.Hour
	// sweepSoftDeleted is the start-up erase of the parties that earlier releases soft-deleted; a seam
	// so the unit tests, which run on a database handle that is not connected, can skip it.
	sweepSoftDeleted = func(ctx context.Context, h *rabbitTransport.Handlers) (int, int, error) {
		return h.EraseDeletedParties(ctx)
	}
)

// outboxStopTimeout bounds how long shutdown waits for the outbox worker goroutine.
const outboxStopTimeout = 5 * time.Second

// waitDone waits for a goroutine's done channel for at most timeout and reports whether
// it finished. A goroutine stuck in a network write (a publish to a stalled broker) must
// not hang shutdown until the orchestrator kills the process.
func waitDone(done <-chan struct{}, timeout time.Duration, what string, logger *slog.Logger) bool {
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		logger.Error("timed out waiting for goroutine to stop", "goroutine", what, "timeout", timeout)
		return false
	}
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	slog.Info("starting party management service")

	shutdown, err := initTracerFn("party-management")
	if err != nil {
		slog.Error("failed to initialize tracer", "error", err)
	} else {
		defer func() { _ = shutdown(context.Background()) }()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := run(ctx, os.Getenv, dialDB, newRabbitConn, runMigrations, newPublisher, newListener, logger); err != nil {
		slog.Error("service exited with error", "error", err)
		exitFn(1)
	}
}

// dialDB opens the database and bounds its connection pool from the DB_* environment
// (pkg/dbpool).
func dialDB(dsn string) (*gorm.DB, error) {
	return gormpool.Open(gormPostgres.Open(dsn), os.Getenv)
}

// Connection names the broker UI lists, so the service's three connections (the manager's, the
// publisher's own and the RPC client's) can be told apart.
const (
	managerConnectionName   = "tmf-party-management"
	publisherConnectionName = "tmf-party-management-publisher"
	rpcConnectionName       = "tmf-party-management-rpc"
)

func newRabbitConn(url string) rmqConnManager {
	return infraRabbit.NewConnectionManager(url, func(u string) (*amqp.Connection, error) {
		return rabbitmq.DialNamed(u, managerConnectionName)
	})
}

func runMigrations(dsn string) error {
	m, err := migrate.New(migrationsURL, dsn)
	if err != nil {
		return err
	}
	defer func() { _, _ = m.Close() }()
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return err
	}
	return nil
}

// newPublisher dials the publisher's own connection: pkg/rabbitmq's publisher redials it after a
// broker connection loss, which a publisher built on connMgr.GetConnection() (a connection
// whose lifecycle the caller owns) cannot do. The caller closes it.
func newPublisher(url string) (rabbitmq.Publisher, error) {
	return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
}

func newListener(connMgr rmqConnManager, autoDeclare bool) (*rabbitTransport.Listener, error) {
	return rabbitTransport.NewListener(connMgr.GetConnection(), autoDeclare)
}

type rmqConnManager interface {
	Connect() error
	Close() error
	GetConnection() *amqp.Connection
	// ReconnectNotify receives a value after the manager replaced a lost connection.
	ReconnectNotify() <-chan struct{}
}

// listenerStarter is what superviseListener runs: a *rabbitTransport.Listener in production.
type listenerStarter interface {
	Start(ctx context.Context, handlers *rabbitTransport.Handlers) error
}

// errListenerStopped is returned by superviseListener when Start returns nil while ctx is live.
var errListenerStopped = errors.New("listener stopped unexpectedly without an error")

// listenerRetryInterval is how often a stopped listener re-checks for a usable connection
// when no reconnect notification arrives (the notification is non-blocking and may be missed).
// A variable so tests can shorten it.
var listenerRetryInterval = time.Second

// connectionLost reports whether the manager currently has no usable connection.
func connectionLost(connMgr rmqConnManager) bool {
	conn := connMgr.GetConnection()
	return conn == nil || conn.IsClosed()
}

// superviseListener runs listener until ctx ends. When it stops because the broker connection
// was lost, it waits for the connection manager to reconnect and then starts a fresh listener on
// the new connection (the old listener holds the dead one). A listener that stops while the
// connection is healthy (for example missing topology) is a real failure and is returned, so the
// process exits and the orchestrator restarts it; so is a listener that cannot be rebuilt.
func superviseListener(
	ctx context.Context,
	connMgr rmqConnManager,
	listener listenerStarter,
	autoDeclare bool,
	handlers *rabbitTransport.Handlers,
	newListenerFn func(rmqConnManager, bool) (*rabbitTransport.Listener, error),
	logger *slog.Logger,
) error {
	for {
		err := listener.Start(ctx, handlers)
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			// Start only returns nil when ctx ends; with ctx live the service would keep
			// running with no consumer, so it is a failure like any other.
			return errListenerStopped
		}
		if !connectionLost(connMgr) {
			return err
		}
		logger.Error("listener stopped after the broker connection was lost, waiting for reconnect", "error", err)

		ticker := time.NewTicker(listenerRetryInterval)
		for connectionLost(connMgr) {
			select {
			case <-ctx.Done():
				ticker.Stop()
				return nil
			case <-connMgr.ReconnectNotify():
			case <-ticker.C:
			}
		}
		ticker.Stop()

		if listener, err = newListenerFn(connMgr, autoDeclare); err != nil {
			return fmt.Errorf("failed to rebuild listener after reconnect: %w", err)
		}
		logger.Info("broker reconnected, restarting listener")
	}
}

func run(
	ctx context.Context,
	envFn func(string) string,
	dbDialFn func(string) (*gorm.DB, error),
	rabbitConnFn func(string) rmqConnManager,
	runMigrationsFn func(string) error,
	newPublisherFn func(string) (rabbitmq.Publisher, error),
	newListenerFn func(rmqConnManager, bool) (*rabbitTransport.Listener, error),
	logger *slog.Logger,
) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// The key of the customer_ref the tombstone ledger and the erasure confirmation hold instead of the
	// person's id (PERSONAL_DATA.md 4.5): without it the service does not start, unless APP_ENV is a
	// development value.
	keys, err := erasure.LoadConsumerKeys(envFn)
	if err != nil {
		return fmt.Errorf("failed to load the erasure keys: %w", err)
	}

	db, err := dbDialFn(cfg.PostgresURL)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}

	if err := runMigrationsFn(cfg.PostgresURL); err != nil {
		return fmt.Errorf("failed to run migrations: %w", err)
	}
	logger.Info("database migrations applied successfully")

	connMgr := rabbitConnFn(cfg.RabbitMQURL)
	if err := connMgr.Connect(); err != nil {
		return fmt.Errorf("failed to connect to rabbitmq: %w", err)
	}
	defer func() { _ = connMgr.Close() }()

	repo := infraPostgres.NewPartyRepository(db, keys, cfg.OutboxRetention)
	publisher, err := newPublisherFn(cfg.RabbitMQURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	// The publisher owns its connection (it redials after a loss); close it on the way out.
	defer func() { _ = publisher.Close() }()
	tm := infraPostgres.NewTransactionManager(db)
	outboxRepo := infraPostgres.NewOutboxRepository(db)
	outboxPublisher := infraPostgres.NewOutboxPublisher(outboxRepo)
	outboxWorker := infraPostgres.NewOutboxWorker(outboxRepo, publisher)

	attachmentWorker := infraPostgres.NewAttachmentDeletionWorker(
		infraPostgres.NewAttachmentDeleter(db, attachmentstore.New(cfg.AttachmentStoreAllowMock)))

	handlers := rabbitTransport.NewHandlers(repo, outboxPublisher, publisher, tm)

	// Wire customer checker for pre-deletion validation.
	customerRPCClient, err := newRPCClient(cfg.RabbitMQURL, rabbitmq.WithConnectionName(rpcConnectionName), rabbitmq.WithLogger(logger))
	if err != nil {
		logger.Warn("failed to create customer RPC client, deletion pre-check disabled", "error", err)
	} else {
		// The client owns its own connection (not connMgr's), so closing it here does not
		// double-close the shared one.
		defer func() { _ = customerRPCClient.Close() }()
		handlers.WithCustomerChecker(infraRabbit.NewCustomerCheckerRPC(customerRPCClient))
	}

	listener, err := newListenerFn(connMgr, cfg.AutoDeclareTopology)
	if err != nil {
		return fmt.Errorf("failed to create listener: %w", err)
	}

	signalCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// run must not return before the outbox worker has logged its stop (main exits right
	// after run and would cut the goroutine off), but the wait is bounded: a publish
	// stalled on a dead broker must not hang the exit. Deferred after connMgr.Close so
	// the wait happens while the connection is still open.
	outboxDone, prunerDone, attachmentsDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(signalCtx)
	}()
	go func() {
		defer close(attachmentsDone)
		attachmentWorker.Start(signalCtx)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(signalCtx, outbox.NewPruner(outboxRepo, cfg.OutboxRetention, outboxPruneInterval))
	}()
	defer func() {
		stop()
		waitDone(outboxDone, outboxStopTimeout, "outbox worker", logger)
		// The pruner's only blocking call is a statement bound to signalCtx, so it ends at once.
		<-prunerDone
		// Its calls to the store are bounded by their own timeout and by signalCtx.
		<-attachmentsDone
	}()

	// The parties that earlier releases soft-deleted are erased now (PERSONAL_DATA.md 3.2): no
	// soft-deleted personal data may remain. Alongside the listener: each party is its own transaction
	// under the lock of its erase, so it is safe against a command for the same party.
	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		erased, failed, err := sweepSoftDeleted(signalCtx, handlers)
		if err != nil {
			logger.Error("could not list the soft-deleted parties", "error", err)
			return
		}
		logger.Info("soft-deleted parties erased", "erased", erased, "failed", failed)
	}()
	defer func() { stop(); <-sweepDone }()

	// A listener that stops after a broker connection loss is restarted on the reconnected
	// connection; one that stops for any other reason leaves the service unable to serve
	// commands, so it is reported to run, which exits with the error and lets the
	// orchestrator restart the process.
	listenerErr := make(chan error, 1)
	if listener != nil {
		go func() {
			if err := superviseListener(signalCtx, connMgr, listener, cfg.AutoDeclareTopology, handlers, newListenerFn, logger); err != nil {
				logger.Error("listener stopped", "error", err)
				listenerErr <- err
			}
		}()
	}

	var cMgr *infraRabbit.ConnectionManager
	if m, ok := connMgr.(*infraRabbit.ConnectionManager); ok {
		cMgr = m
	}
	healthHandler := transportHttp.NewHealthHandler(db, cMgr)
	metricsHandler := transportHttp.MetricsHandler()

	mux := http.NewServeMux()
	mux.Handle("/health", healthHandler)
	mux.Handle("/metrics", metricsHandler)

	srv := &http.Server{
		Addr:    ":" + cfg.HTTPPort,
		Handler: mux,
	}

	// A failed HTTP server (port in use) leaves the service without health and metrics
	// endpoints, so like the listener it is reported to run, which exits non-zero.
	httpErr := make(chan error, 1)
	go func() {
		logger.Info("starting health check server", "addr", ":"+cfg.HTTPPort)
		ln, err := listenHTTP("tcp", srv.Addr)
		if err == nil {
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("health check server failed", "error", err)
			httpErr <- err
		}
	}()

	logger.Info("party management service is running")

	var runErr error
	select {
	case <-signalCtx.Done():
	case err := <-listenerErr:
		runErr = fmt.Errorf("listener stopped: %w", err)
	case err := <-httpErr:
		runErr = fmt.Errorf("http server failed: %w", err)
	}
	logger.Info("shutting down gracefully...")
	stop()

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("health check server forced to shutdown", "error", err)
	}

	time.Sleep(1 * time.Second)
	logger.Info("service stopped")
	return runErr
}
