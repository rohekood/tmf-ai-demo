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
	"tmf/pkg/envconfig"
	"tmf/pkg/erasure"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/adapter/handler"
	"tmf/services/pricing/internal/adapter/repository"
	"tmf/services/pricing/internal/adapter/worker"
	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
)

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-pricing"
	publisherConnectionName = "tmf-pricing-publisher"
)

// Exchanges the service consumes from (provisioned in scripts/rabbitmq/definitions.json) and the
// one its outbox publishes to: the commands go back to the cart through ex.domain.commerce.
const (
	commerceExchange = "ex.domain.commerce"
	catalogExchange  = "catalog_events"
	customerExchange = "tmf.events" // also carries the campaign events
)

// The GDPR erasure consumer (docs/architecture/PERSONAL_DATA.md s.4.3): evt.customer.deleted on
// the exchange customer.events, on the service's own durable queue (a queue per service, so one
// service's failure never blocks another's erasure) named by PRICING_ERASURE_QUEUE, normally
// q.pricing.customer.erasure with its dead-letter exchange and DLQ. It is off while the variable is
// unset: the queue and its binding live in scripts/rabbitmq/definitions.json and the chart, which
// must provision them first (docs/ARCHITECTURE.md of this service, section "GDPR erasure"), because
// the broker declares queues passively and a queue missing there would stop the consumers.
const (
	erasureQueueEnv    = "PRICING_ERASURE_QUEUE"
	erasureExchange    = "customer.events"
	evtCustomerDeleted = "evt.customer.deleted"
)

// Seams for tests: the process exit and the RabbitMQ constructors, so run's error paths
// (constructor and Subscribe failures) can be exercised without breaking a live broker.
var (
	exit       = os.Exit
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumers' connection.
	rabbitRetryDelay = 2 * time.Second
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
	runOutbox       = func(ctx context.Context, w *worker.OutboxWorker) { w.Start(ctx) }
	runPruner       = func(ctx context.Context, p *worker.PendingCartPruner) { p.Start(ctx) }
	newConsumerFunc = rabbitmq.NewConsumerWithConnection
	// listenProbes binds the probe server; tests wrap it to learn the port the kernel assigned to
	// a test port, instead of probing for a free port and racing other processes for it.
	listenProbes = health.Listen
)

const (
	// defaultPendingCartTTL is how long a pending cart waits for its replica row before it is
	// considered abandoned and pruned.
	defaultPendingCartTTL = 30 * 24 * time.Hour
	// pendingCartPruneInterval is how often abandoned pending carts are looked for.
	pendingCartPruneInterval = time.Hour
)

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

func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	// 1. Config
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = "amqp://guest:guest@localhost:5672/"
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

	// PRICING_VAT_RATE is the VAT rate added to every priced cart, a fraction (0.2 is 20%);
	// unset means no tax.
	vatRate, err := domain.ParseVATRate(getEnv("PRICING_VAT_RATE"))
	if err != nil {
		return fmt.Errorf("invalid PRICING_VAT_RATE: %w", err)
	}
	// PRICING_TAX_RATES maps tax categories (carried by the catalog's offering prices) to their
	// rates: "category=rate" or "category@REGION=rate", comma-separated, e.g.
	// "reduced=0.10,books=0". An offering without a listed category takes PRICING_VAT_RATE.
	taxRates, err := domain.ParseTaxRates(getEnv("PRICING_TAX_RATES"))
	if err != nil {
		return fmt.Errorf("invalid PRICING_TAX_RATES: %w", err)
	}
	tax := domain.TaxTable{Default: vatRate, Rates: taxRates}

	// PRICING_PENDING_CART_TTL is how long a cart waits unpriced for a replica row before its
	// pending record is pruned as abandoned.
	pendingTTL, err := envconfig.PositiveDuration("PRICING_PENDING_CART_TTL", getEnv("PRICING_PENDING_CART_TTL"), defaultPendingCartTTL, "720h")
	if err != nil {
		return err
	}

	// The usage price endpoint (Rating's question, section 2 of docs/ARCHITECTURE.md) accepts only
	// the tokens of the configured issuer and audience. Both unset means the endpoint is not
	// configured and answers 503 (the compose file and the deployments that run no usage rating
	// need no token issuer); one set without the other is a startup error, so the endpoint can
	// never be served unauthenticated.
	authn, err := usageAuth(getEnv)
	if err != nil {
		return err
	}

	// With the erasure consumer on, the erasure keys are required: without ERASURE_REF_KEY the
	// service does not start, unless APP_ENV is one of dev, development, test or local (then the
	// public development key is used and a warning logged).
	erasureQueue := getEnv(erasureQueueEnv)
	var erasureKeys *erasure.Keys
	if erasureQueue != "" {
		if erasureKeys, err = erasure.LoadConsumerKeys(getEnv); err != nil {
			return err
		}
	} else {
		slog.Warn(erasureQueueEnv + " is not set: evt.customer.deleted is not consumed, a deleted customer's tier and pending carts are not erased")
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

	// 4. Infrastructure (RabbitMQ)
	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	// 5. Layers
	var repoOpts []repository.Option
	if erasureKeys != nil {
		repoOpts = append(repoOpts, repository.WithErasureKeys(erasureKeys))
	}
	repo := repository.NewRepository(db, repoOpts...)
	repricing := usecase.NewRepriceUseCase(repo, tax)
	h := handler.NewPricingHandler(
		usecase.NewPriceCartUseCase(repo, tax),
		usecase.NewSyncCatalogUseCase(repo, repricing),
		usecase.NewSyncCustomerUseCase(repo, repricing),
		usecase.NewSyncCampaignUseCase(repo),
	)

	// 6. Workers
	outboxWorker := worker.NewOutboxWorker(db, pub, commerceExchange)
	pruner := worker.NewPendingCartPruner(repo, pendingTTL, pendingCartPruneInterval)

	// 7. Listeners. They run on the broker connection and die with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds them on the
	// first connection and rebuilds them on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		var consumers []rabbitmq.Consumer
		stop := func() {
			for _, c := range consumers {
				_ = c.Close()
			}
		}
		// listen builds one consumer and subscribes it to its routing keys; on a failure it
		// closes everything built so far.
		listen := func(exchange, queue string, handle rabbitmq.ConsumerHandler, keys ...string) error {
			c, err := newConsumerFunc(conn, exchange, queue, rabbitmq.WithMessageTimeout(30*time.Second))
			if err != nil {
				stop()
				return fmt.Errorf("failed to create consumer %s: %w", queue, err)
			}
			consumers = append(consumers, c)
			for _, key := range keys {
				if err := c.Subscribe(key, handle); err != nil {
					stop()
					return fmt.Errorf("failed to subscribe %s to %s: %w", queue, key, err)
				}
			}
			return nil
		}

		if err := listen(commerceExchange, "q.pricing.cart.events", h.HandleCartUpdated, rabbitmq.EvtCartSessionUpdated); err != nil {
			return nil, err
		}
		if err := listen(catalogExchange, "q.pricing.catalog.sync", h.HandleCatalogEvent, "evt.catalog.offering.#"); err != nil {
			return nil, err
		}
		if err := listen(customerExchange, "q.pricing.customer.sync", h.HandleCustomerEvent, "evt.customer.created", "evt.customer.updated"); err != nil {
			return nil, err
		}
		if err := listen(customerExchange, "q.pricing.campaign.sync", h.HandleCampaignEvent, "evt.campaign.created", "evt.campaign.updated", "evt.campaign.deleted"); err != nil {
			return nil, err
		}
		if erasureKeys != nil {
			// evt.customer.deleted: erase the customer's tier, pending carts, audit rows and outbox rows
			// in one transaction. A malformed body is dead-lettered without retries, a database
			// failure is retried.
			eraser := repository.NewEraser(db, erasureKeys)
			if err := listen(erasureExchange, erasureQueue, erasure.Handler(eraser.EraseCustomer), evtCustomerDeleted); err != nil {
				return nil, err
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

	// HTTP server: /healthz is liveness (no dependencies), /readyz and /health report the
	// database and the supervisor's current broker connection.
	// The usage price endpoint shares the probe server's port.
	mux := http.NewServeMux()
	mux.Handle("/", health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler())
	handler.NewUsagePriceAPI(usecase.NewUsagePriceUseCase(repo, tax), authn).Register(mux)
	probes, err := listenProbes(":"+port, mux)
	if err != nil {
		return fmt.Errorf("failed to start health server: %w", err)
	}
	defer probes.Close()

	// 8. Start. Run waits for the worker before returning, so no tick is left running against
	// the pool or the publisher closed by the defers above (deferred last, run first).
	outboxDone := make(chan struct{})
	go func() {
		defer close(outboxDone)
		runOutbox(ctx, outboxWorker)
	}()
	defer func() { <-outboxDone }()
	prunerDone := make(chan struct{})
	go func() {
		defer close(prunerDone)
		runPruner(ctx, pruner)
	}()
	defer func() { <-prunerDone }()

	slog.Info("Pricing Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}

// usageAuth builds the authenticator of the usage price endpoint from AUTH_ISSUER_URL and
// AUTH_AUDIENCE (pkg/apiauth). With neither set it returns nil, which mounts the endpoint as a
// 503.
func usageAuth(getEnv func(string) string) (apiauth.Authenticator, error) {
	if getEnv(apiauth.EnvIssuerURL) == "" && getEnv(apiauth.EnvAudience) == "" {
		slog.Warn("AUTH_ISSUER_URL and AUTH_AUDIENCE are not set: the usage price endpoint answers 503")
		return nil, nil
	}
	return apiauth.FromEnv(getEnv)
}
