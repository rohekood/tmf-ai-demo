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
	"tmf/pkg/envconfig"
	"tmf/pkg/erasure"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/agreement/internal/adapter/handler"
	"tmf/services/agreement/internal/adapter/repository"
	"tmf/services/agreement/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
)

// connectionName is the name the broker UI lists the service's connection under.
const connectionName = "tmf-agreement"

// The exchange the service consumes Order Management's order-completed events from, and the queue bound
// to it (provisioned in scripts/rabbitmq/definitions.json).
const (
	orderExchange  = "ex.domain.order"
	agreementQueue = "q.agreement"
)

// The customer's deletion arrives on its own durable queue, so one service's failure never blocks
// another's erasure (docs/architecture/PERSONAL_DATA.md 4.3; provisioned in
// scripts/rabbitmq/definitions.json with a dead-letter exchange and queue).
const (
	customerEventsExchange = "customer.events"
	erasureQueue           = "q.agreement.customer.erasure"
)

// publisherConnectionName is the name the broker UI lists the erasure confirmations' connection under.
const publisherConnectionName = "tmf-agreement-publisher"

// defaultAgreementValidity is how long a new agreement can be signed or declined unless
// AGREEMENT_VALIDITY says otherwise.
const defaultAgreementValidity = 30 * 24 * time.Hour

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
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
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

	// 1. Config
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = "amqp://guest:guest@localhost:5672/"
	}
	validity, err := envconfig.PositiveDuration("AGREEMENT_VALIDITY", getEnv("AGREEMENT_VALIDITY"), defaultAgreementValidity, "720h")
	if err != nil {
		return err
	}
	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return fmt.Errorf("DB_URL environment variable is required")
	}
	// The key of the erasure ledger and of the confirmations: the service does not start without
	// ERASURE_REF_KEY unless APP_ENV is dev, development, test or local.
	keys, err := erasure.LoadConsumerKeys(getEnv)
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
	repo := repository.NewRepository(db, keys)
	uc := usecase.NewAgreementUseCase(repo, validity)
	events := handler.NewEventHandler(uc)
	// The service has no outbox, so the erasure confirmation is published directly, after the commit
	// and again on every redelivery of evt.customer.deleted; a failed publish is retried.
	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()
	eraser := handler.NewErasureHandler(usecase.NewEraseCustomer(repository.NewErasureStore(db, keys), keys, erasure.NewConfirmationPublisher(pub), time.Now))

	// 5. Listener. It runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, orderExchange, agreementQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", agreementQueue, err)
		}
		if err := c.Subscribe(rabbitmq.EvtOrderManagementCompleted, events.HandleOrderCompleted); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", agreementQueue, rabbitmq.EvtOrderManagementCompleted, err)
		}
		xc, err := newConsumerFunc(conn, customerEventsExchange, erasureQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", erasureQueue, err)
		}
		if err := eraser.Bind(xc); err != nil {
			_ = xc.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s: %w", erasureQueue, err)
		}
		return func() { _ = xc.Close(); _ = c.Close() }, nil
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
	root.Handle("/", health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler())
	probes, err := listenProbes(":"+port, root)
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer probes.Close()

	slog.Info("Agreement Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
