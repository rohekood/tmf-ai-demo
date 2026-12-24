package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/agreement/internal/adapter/handler"
	"tmf/services/agreement/internal/adapter/health"
	"tmf/services/agreement/internal/adapter/ordersource"
	"tmf/services/agreement/internal/adapter/repository"
	"tmf/services/agreement/internal/adapter/worker"
	"tmf/services/agreement/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
)

// connectionName is the name the broker UI lists the service's connection under.
const connectionName = "tmf-agreement"

// The exchange the service consumes the checkout saga's status events from, and the queue bound
// to it (provisioned in scripts/rabbitmq/definitions.json).
const (
	orderExchange  = "ex.domain.order"
	agreementQueue = "q.agreement"
)

// defaultOrderManagementURL is where Order Management is reached unless ORDER_MANAGEMENT_URL says
// otherwise (its compose and cluster service name).
const defaultOrderManagementURL = "http://order-management:8080"

// Reconciler settings: how often the pending orders are retried unless RECONCILE_INTERVAL says
// otherwise, and how many are retried per sweep.
const (
	defaultReconcileInterval = time.Minute
	reconcileBatch           = 100
	// defaultAgreementValidity is how long a new agreement can be signed or declined unless
	// AGREEMENT_VALIDITY says otherwise.
	defaultAgreementValidity = 30 * 24 * time.Hour
	// defaultPendingOrderTTL is how long a pending order is retried unless PENDING_ORDER_TTL says
	// otherwise; after it the order is logged and dropped.
	defaultPendingOrderTTL = 7 * 24 * time.Hour
)

// Seams for tests: the process exit and the RabbitMQ constructors, so run's error paths
// (constructor and Subscribe failures) can be exercised without breaking a live broker.
var (
	exit       = os.Exit
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newConsumerFunc  = rabbitmq.NewConsumerWithConnection
	// listenProbes binds the HTTP server; tests wrap it to learn the port the kernel assigned to
	// a test port, instead of probing for a free port and racing other processes for it.
	listenProbes = health.Listen
)

// defaultHealthPort is the HTTP server's port unless HTTP_PORT says otherwise; a variable so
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

	// 1. Config
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = "amqp://guest:guest@localhost:5672/"
	}
	orderURL := getEnv("ORDER_MANAGEMENT_URL")
	if orderURL == "" {
		orderURL = defaultOrderManagementURL
	}
	reconcileInterval := defaultReconcileInterval
	if v := getEnv("RECONCILE_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("RECONCILE_INTERVAL %q must be a positive duration such as 30s", v)
		}
		reconcileInterval = d
	}
	pendingTTL := defaultPendingOrderTTL
	if v := getEnv("PENDING_ORDER_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("PENDING_ORDER_TTL %q must be a positive duration such as 168h", v)
		}
		pendingTTL = d
	}
	validity := defaultAgreementValidity
	if v := getEnv("AGREEMENT_VALIDITY"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("AGREEMENT_VALIDITY %q must be a positive duration such as 720h", v)
		}
		validity = d
	}
	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return fmt.Errorf("DB_URL environment variable is required")
	}
	// The port must be an integer in 1-65535: 0 would let the kernel pick a port nothing can
	// probe. Tests that need a kernel-assigned port rewrite the address in the listenProbes seam.
	port, err := httpport.Resolve(getEnv("HTTP_PORT"), defaultHealthPort)
	if err != nil {
		return err
	}

	// 2. Database connection
	db, err := gormpool.Open(gormPostgres.Open(dbURL), getEnv)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	// Close the pool when run returns, so repeated runs in one process (tests) do not exhaust
	// the database's connection limit. DB() cannot fail for the postgres driver's *sql.DB pool.
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()

	// 3. Database migrations
	m, err := migrate.New("file://internal/infrastructure/postgres/migrations", dbURL)
	if err != nil {
		return fmt.Errorf("failed to initialize migrations: %w", err)
	}
	defer func() { _, _ = m.Close() }()
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return fmt.Errorf("failed to run migrations: %w", err)
	}
	slog.Info("database migrations applied successfully")

	// 4. Layers
	repo := repository.NewRepository(db)
	uc := usecase.NewAgreementUseCase(repo, ordersource.New(orderURL), pendingTTL, validity)
	events := handler.NewEventHandler(uc)

	// 5. Listener. It runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, orderExchange, agreementQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", agreementQueue, err)
		}
		if err := c.Subscribe(rabbitmq.EvtOrderSagaStatusChanged, events.HandleSagaStatusChanged); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", agreementQueue, rabbitmq.EvtOrderSagaStatusChanged, err)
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

	// One HTTP server: the TMF651 API under /tmf-api/, the probes everywhere else
	// (/healthz is liveness, /readyz and /health report the database and the supervisor's current
	// broker connection).
	root := http.NewServeMux()
	root.Handle("/tmf-api/", handler.NewRestHandler(uc).Handler())
	root.Handle("/", health.New(sqlDB.PingContext, sup.Conn).Handler())
	probes, err := listenProbes(":"+port, root)
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer probes.Close()

	// The reconciler backfills the agreements of orders whose event failed (Order Management down).
	reconciler := worker.NewReconciler(uc, reconcileInterval, reconcileBatch)
	reconcilerDone := make(chan struct{})
	go func() {
		defer close(reconcilerDone)
		reconciler.Start(ctx)
	}()
	defer func() { <-reconcilerDone }()

	slog.Info("Agreement Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
