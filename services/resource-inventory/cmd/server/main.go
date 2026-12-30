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
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/resource-inventory/internal/adapter/handler"
	"tmf/services/resource-inventory/internal/adapter/repository"
	"tmf/services/resource-inventory/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
)

// connectionName is the name the broker UI lists the service's connection under.
const connectionName = "tmf-resource-inventory"

// The exchange the service consumes Resource Allocation's resource order events from, and the queue
// bound to it (provisioned in scripts/rabbitmq/definitions.json).
const (
	evtResourceOrderCompleted = "evt.resource.order.completed"
	evtResourceOrderCancelled = "evt.resource.order.cancelled"
	resourceExchange          = "ex.domain.resource"
	inventoryQueue            = "q.resource.inventory"
)

// The activation results come on the service exchange, so they need a queue of their own
// (provisioned in scripts/rabbitmq/definitions.json): the consumer of a queue reads one exchange.
const (
	evtServiceActivationCompleted = "evt.service.activation.completed"
	serviceExchange               = "ex.domain.service"
	activationQueue               = "q.resource.inventory.activation"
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

	// 4. Layers
	repo := repository.NewRepository(db)
	uc := usecase.NewResourceUseCase(repo)
	events := handler.NewEventHandler(uc)

	// 5. Listener. It runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, resourceExchange, inventoryQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", inventoryQueue, err)
		}
		subscribe := func(c rabbitmq.Consumer, queue, key string, h rabbitmq.ConsumerHandler) error {
			if err := c.Subscribe(key, h); err != nil {
				return fmt.Errorf("failed to subscribe %s to %s: %w", queue, key, err)
			}
			return nil
		}
		for _, sub := range []struct {
			key string
			h   rabbitmq.ConsumerHandler
		}{
			{evtResourceOrderCompleted, events.HandleResourceOrderCompleted},
			{evtResourceOrderCancelled, events.HandleResourceOrderCancelled},
		} {
			if err := subscribe(c, inventoryQueue, sub.key, sub.h); err != nil {
				_ = c.Close()
				return nil, err
			}
		}
		ac, err := newConsumerFunc(conn, serviceExchange, activationQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", activationQueue, err)
		}
		if err := subscribe(ac, activationQueue, evtServiceActivationCompleted, events.HandleServiceActivationCompleted); err != nil {
			_ = ac.Close()
			_ = c.Close()
			return nil, err
		}
		return func() { _ = ac.Close(); _ = c.Close() }, nil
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
	// path, the TMF639 read API and an unknown one alike, is behind the token check (a 401 without a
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

	slog.Info("Resource Inventory Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
