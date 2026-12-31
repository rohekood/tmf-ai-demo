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

	"tmf/pkg/apiauth"
	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/erasure"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-inventory/internal/adapter/handler"
	"tmf/services/service-inventory/internal/adapter/repository"
	"tmf/services/service-inventory/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
)

// connectionName is the name the broker UI lists the service's connection under.
const connectionName = "tmf-service-inventory"

// The exchange the service consumes Service Ordering's service order state events from, and the queue bound
// to it (provisioned in scripts/rabbitmq/definitions.json).
const (
	// evtServiceOrderStateChanged is the routing key of the service order state events.
	evtServiceOrderStateChanged = "evt.service.order.state.changed"
	serviceExchange             = "ex.domain.service"
	inventoryQueue              = "q.service.inventory"
)

// The product order cancel: Order Management's evt.order.management.cancelled terminates the services of
// the order, on a queue of its own (provisioned in scripts/rabbitmq/definitions.json).
const (
	evtProductOrderCancelled = "evt.order.management.cancelled"
	orderExchange            = "ex.domain.order"
	cancelQueue              = "q.service.inventory.cancel"
)

// The exchange the service consumes the customer's deletion from, and its own durable queue for the
// erase (docs/architecture/PERSONAL_DATA.md 4.3). The queue name is configurable (ERASURE_QUEUE)
// because the queue and its binding are provisioned outside this service (see
// services/service-inventory/docs/ARCHITECTURE.md, "Erasure topology"); in a deployment that
// declares queues passively the service does not start until they exist.
const (
	customerExchange = "customer.events"
	customerDeleted  = "evt.customer.deleted"
	// defaultErasureQueue is the queue of the contract: q.<service>.customer.erasure.
	defaultErasureQueue = "q.service-inventory.customer.erasure"
	// publisherConnection names the connection the erasure confirmations are published on.
	publisherConnection = "tmf-service-inventory-publisher"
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
	// newPublisher builds the publisher of the erasure confirmations.
	newPublisher = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnection)
	}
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

	// 1. Config. AUTH_ISSUER_URL and AUTH_AUDIENCE are required too (see pkg/apiauth).
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = "amqp://guest:guest@localhost:5672/"
	}
	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return fmt.Errorf("DB_URL environment variable is required")
	}
	// The REST API accepts only the tokens of the configured issuer and audience: without them the
	// service does not start, so it can never serve its API unauthenticated. Checked before the
	// database is opened.
	authn, err := apiauth.FromEnv(getEnv)
	if err != nil {
		return err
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

	// 4. Layers. The keys of the erasure ledger and confirmations: the service does not start
	// without ERASURE_REF_KEY unless APP_ENV is dev, development, test or local.
	keys, err := erasure.LoadConsumerKeys(getEnv)
	if err != nil {
		return err
	}
	erasureQueue := getEnv("ERASURE_QUEUE")
	if erasureQueue == "" {
		erasureQueue = defaultErasureQueue
	}
	// The service has no outbox, so the erasure confirmation is published directly, after the
	// commit and again on every redelivery of evt.customer.deleted.
	publisher, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = publisher.Close() }()
	repo := repository.NewRepository(db, keys)
	uc := usecase.NewServiceUseCase(repo, keys, erasure.NewConfirmationPublisher(publisher))
	events := handler.NewEventHandler(uc)

	// 5. Listener. It runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, serviceExchange, inventoryQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", inventoryQueue, err)
		}
		if err := c.Subscribe(evtServiceOrderStateChanged, events.HandleServiceOrderStateChanged); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", inventoryQueue, evtServiceOrderStateChanged, err)
		}
		cancels, err := newConsumerFunc(conn, orderExchange, cancelQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", cancelQueue, err)
		}
		if err := cancels.Subscribe(evtProductOrderCancelled, events.HandleProductOrderCancelled); err != nil {
			_ = cancels.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", cancelQueue, evtProductOrderCancelled, err)
		}
		erasures, err := newConsumerFunc(conn, customerExchange, erasureQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = cancels.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", erasureQueue, err)
		}
		if err := erasures.Subscribe(customerDeleted, events.HandleCustomerDeleted); err != nil {
			_ = erasures.Close()
			_ = cancels.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", erasureQueue, customerDeleted, err)
		}
		return func() { _ = erasures.Close(); _ = cancels.Close(); _ = c.Close() }, nil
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

	// One HTTP server on one mux: the probes (/healthz is liveness, /readyz and /health report the
	// database and the supervisor's current broker connection) are the only open paths; every other
	// path, the TMF638 read API and an unknown one alike, is behind the token check (a 401 without a
	// valid token, so an unknown path is not a map of the API).
	mux := http.NewServeMux()
	handler.NewRestHandler(uc, authn).Register(mux)
	probeHandler := health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler()
	for _, p := range []string{"GET /healthz", "GET /readyz", "GET /health"} {
		mux.Handle(p, probeHandler)
	}
	probes, err := listenProbes(":"+port, mux)
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer probes.Close()

	slog.Info("Service Inventory Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
