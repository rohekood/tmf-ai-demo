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
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/quote/internal/adapter/handler"
	"tmf/services/quote/internal/adapter/repository"
	"tmf/services/quote/internal/adapter/worker"
	"tmf/services/quote/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
)

// connectionName is the name the broker UI lists the service's connection under.
const connectionName = "tmf-quote"

// publisherConnectionName is the name the outbox relay's connection is listed under.
const publisherConnectionName = "tmf-quote-publisher"

// The exchange the service consumes the cart's priced events from, and the queue bound to it
// (provisioned in scripts/rabbitmq/definitions.json).
const (
	cartExchange = "ex.domain.commerce"
	cartQueue    = "q.quote.cart.priced"
	// cartUpdatedQueue receives evt.cart.session.updated: the version a cart reached, so a quote
	// is refused while Pricing has not priced it.
	cartUpdatedQueue = "q.quote.cart.updated"
	// quoteExchange is where evt.quote.accepted is published (the sales domain).
	quoteExchange = "ex.domain.sales"
)

// The queue that carries Customer Management's evt.customer.deleted: Quote's own durable queue (a
// queue per service, so one service's failure never blocks another's erasure), with its dead-letter
// exchange and DLQ, provisioned in scripts/rabbitmq/definitions.json
// (docs/architecture/PERSONAL_DATA.md s.4.3).
const (
	customerExchange   = "customer.events"
	erasureQueue       = "q.quote.customer.erasure"
	evtCustomerDeleted = "evt.customer.deleted"
)

const (
	// defaultCartReplicaTTL is how long a cart's replica rows are kept after the cart's last
	// event before the pruner removes them as closed or abandoned.
	defaultCartReplicaTTL = 30 * 24 * time.Hour
)

// defaultOutboxRetention is how long a PUBLISHED outbox row is kept (for diagnosis and replay)
// before the outbox pruner deletes it.
const defaultOutboxRetention = 7 * 24 * time.Hour

// outboxPruneInterval is how often published outbox rows are looked for; a variable so a test
// can shorten it.
var outboxPruneInterval = time.Hour

// cartReplicaPruneInterval is how often closed or abandoned carts are looked for; a variable so
// a test can shorten it.
var cartReplicaPruneInterval = time.Hour

// defaultValidity is how long a quote is valid unless QUOTE_VALIDITY says otherwise.
const defaultValidity = 30 * 24 * time.Hour

// Seams for tests: the process exit and the RabbitMQ constructors, so run's error paths
// (constructor and Subscribe failures) can be exercised without breaking a live broker.
var (
	exit       = os.Exit
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newConsumerFunc  = rabbitmq.NewConsumerWithConnection
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
	runOutbox       = func(ctx context.Context, w *worker.OutboxWorker) { w.Start(ctx) }
	runPruner       = func(ctx context.Context, p *worker.CartReplicaPruner) { p.Start(ctx) }
	runOutboxPruner = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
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
	validity, err := envconfig.PositiveDuration("QUOTE_VALIDITY", getEnv("QUOTE_VALIDITY"), defaultValidity, "720h")
	if err != nil {
		return err
	}
	replicaTTL, err := envconfig.PositiveDuration("QUOTE_CART_REPLICA_TTL", getEnv("QUOTE_CART_REPLICA_TTL"), defaultCartReplicaTTL, "720h")
	if err != nil {
		return err
	}
	outboxRetention, err := envconfig.PositiveDuration("QUOTE_OUTBOX_RETENTION", getEnv("QUOTE_OUTBOX_RETENTION"), defaultOutboxRetention, "720h")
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

	// The erasure keys: without ERASURE_REF_KEY the service does not start, unless APP_ENV is one of
	// dev, development, test or local (then the public development key is used and a warning logged).
	erasureKeys, err := erasure.LoadConsumerKeys(getEnv)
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

	// 4. Infrastructure (RabbitMQ publisher of the outbox relay)
	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	// 5. Layers and workers
	repo := repository.NewRepository(db, repository.WithErasureKeys(erasureKeys))
	eraser := repository.NewEraser(db, erasureKeys, outboxRetention)
	uc := usecase.NewQuoteUseCase(repo, validity)
	events := handler.NewEventHandler(uc)
	outboxWorker := worker.NewOutboxWorker(db, pub, quoteExchange)
	pruner := worker.NewCartReplicaPruner(repo, replicaTTL, cartReplicaPruneInterval)
	outboxPruner := outbox.NewPruner(repo, outboxRetention, outboxPruneInterval)

	// 6. Listeners. It runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		var consumers []rabbitmq.Consumer
		stop := func() {
			for _, c := range consumers {
				_ = c.Close()
			}
		}
		for _, l := range []struct {
			exchange, queue, key string
			fn                   rabbitmq.ConsumerHandler
		}{
			{cartExchange, cartQueue, rabbitmq.EvtCartSessionPriced, events.HandleCartPriced},
			{cartExchange, cartUpdatedQueue, rabbitmq.EvtCartSessionUpdated, events.HandleCartUpdated},
			// evt.customer.deleted: erase the customer's quotes, priced carts, audit rows and outbox rows
			// in one transaction. A malformed body is dead-lettered without retries, a database failure
			// is retried.
			{customerExchange, erasureQueue, evtCustomerDeleted, erasure.Handler(eraser.EraseCustomer)},
		} {
			c, err := newConsumerFunc(conn, l.exchange, l.queue, rabbitmq.WithMessageTimeout(30*time.Second))
			if err != nil {
				stop()
				return nil, fmt.Errorf("failed to create consumer %s: %w", l.queue, err)
			}
			consumers = append(consumers, c)
			if err := c.Subscribe(l.key, l.fn); err != nil {
				stop()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", l.queue, l.key, err)
			}
		}
		return stop, nil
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

	// One HTTP server: the TMF648 API under /tmf-api/, the probes everywhere else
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

	// 7. Start. Run waits for the workers before returning, so no tick is left running against
	// the pool or the publisher closed by the defers above (deferred last, run first).
	outboxDone, prunerDone, outboxPrunerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(outboxDone)
		runOutbox(ctx, outboxWorker)
	}()
	go func() {
		defer close(prunerDone)
		runPruner(ctx, pruner)
	}()
	go func() {
		defer close(outboxPrunerDone)
		runOutboxPruner(ctx, outboxPruner)
	}()
	defer func() { <-outboxDone; <-prunerDone; <-outboxPrunerDone }()

	slog.Info("Quote Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
