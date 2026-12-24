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

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/envconfig"
	"tmf/pkg/httpport"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/adapter/handler"
	"tmf/services/order-decomposition/internal/adapter/health"
	"tmf/services/order-decomposition/internal/adapter/repository"
	"tmf/services/order-decomposition/internal/adapter/worker"
	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
)

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-order-decomposition"
	publisherConnectionName = "tmf-order-decomposition-publisher"
)

// The exchange the service consumes Order Management's order-completed events from and the queue
// bound to it, and the exchange it publishes the service-order command to (all provisioned in
// scripts/rabbitmq/definitions.json).
const (
	orderExchange   = "ex.domain.order"
	decomposeQueue  = "q.order.decomposition"
	serviceExchange = "ex.domain.service"
)

// Seams for tests: the process exit and the RabbitMQ constructors, so run's error paths
// (constructor and Subscribe failures) can be exercised without breaking a live broker.
var (
	exit       = os.Exit
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
	runOutbox       = func(ctx context.Context, w *worker.OutboxWorker) { w.Start(ctx) }
	runOutboxPruner = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	newConsumerFunc = rabbitmq.NewConsumerWithConnection
	// listenProbes binds the probe server; tests wrap it to learn the port the kernel assigned to
	// a test port, instead of probing for a free port and racing other processes for it.
	listenProbes = health.Listen
)

// defaultOutboxRetention is how long a PUBLISHED outbox row is kept (for diagnosis and replay)
// before the outbox pruner deletes it.
const defaultOutboxRetention = 7 * 24 * time.Hour

// outboxPruneInterval is how often published outbox rows are looked for; a variable so a test
// can shorten it.
var outboxPruneInterval = time.Hour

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

// extraFiberOfferings parses DECOMPOSITION_FIBER_OFFERING_IDS: a comma separated list of product
// offering ids (the catalog's generated ones) that decompose like the Fiber 1G bundle.
func extraFiberOfferings(v string) []string {
	var ids []string
	for _, id := range strings.Split(v, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	// 1. Config
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = "amqp://guest:guest@localhost:5672/"
	}
	outboxRetention, err := envconfig.PositiveDuration("ORDER_DECOMPOSITION_OUTBOX_RETENTION", getEnv("ORDER_DECOMPOSITION_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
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
	rules := domain.DefaultRules(extraFiberOfferings(getEnv("DECOMPOSITION_FIBER_OFFERING_IDS"))...)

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

	// 4. Infrastructure (RabbitMQ)
	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	// 5. Layers
	repo := repository.NewRepository(db)
	uc := usecase.NewDecompositionUseCase(repo, rules)
	events := handler.NewEventHandler(uc)

	// 6. Workers
	outboxWorker := worker.NewOutboxWorker(db, pub, serviceExchange)
	outboxPruner := outbox.NewPruner(repo, outboxRetention, outboxPruneInterval)

	// 7. Listener. It runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, orderExchange, decomposeQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", decomposeQueue, err)
		}
		if err := c.Subscribe(rabbitmq.EvtOrderManagementCompleted, events.HandleOrderCompleted); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", decomposeQueue, rabbitmq.EvtOrderManagementCompleted, err)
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

	// The probes: /healthz is liveness, /readyz and /health report the database and the
	// supervisor's current broker connection. The service has no other HTTP surface.
	probes, err := listenProbes(":"+port, health.New(sqlDB.PingContext, sup.Conn).Handler())
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer probes.Close()

	// 8. Start. Run waits for the workers before returning, so no tick is left running against
	// the pool or the publisher closed by the defers above (deferred last, run first).
	outboxDone, outboxPrunerDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(outboxDone)
		runOutbox(ctx, outboxWorker)
	}()
	go func() {
		defer close(outboxPrunerDone)
		runOutboxPruner(ctx, outboxPruner)
	}()
	defer func() { <-outboxDone; <-outboxPrunerDone }()

	slog.Info("Order Decomposition Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
