package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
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
	"tmf/services/shopping-cart/internal/adapter/configurator"
	"tmf/services/shopping-cart/internal/adapter/handler"
	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/adapter/rpc"
	"tmf/services/shopping-cart/internal/adapter/worker"
	"tmf/services/shopping-cart/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-shopping-cart"
	publisherConnectionName = "tmf-shopping-cart-publisher"
	rpcConnectionName       = "tmf-shopping-cart-qualification-rpc"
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
	newRPCClient = rabbitmq.NewRPCClient
	runOutbox    = func(ctx context.Context, w *worker.OutboxWorker) { w.Start(ctx) }
	// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test
	// can observe it. outboxPruneInterval is how often it looks, a variable so a test can
	// shorten it.
	runOutboxPruner     = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	outboxPruneInterval = time.Hour
	// runRetention runs the retention job (abandoned carts, erasure ledger) until ctx ends; a seam
	// so a test can observe it.
	runRetention    = func(ctx context.Context, j *worker.RetentionJob) { j.Start(ctx) }
	newConsumerFunc = rabbitmq.NewConsumerWithConnection
	// listenProbes binds the probe server; tests wrap it to learn the port the kernel assigned to
	// a test port, instead of probing for a free port and racing other processes for it.
	listenProbes = health.Listen
)

// The queue that carries Customer Management's evt.customer.deleted: the Shopping Cart's own durable
// queue (a queue per service, so one service's failure never blocks another's erasure), with its
// dead-letter exchange and DLQ, provisioned in scripts/rabbitmq/definitions.json
// (docs/architecture/PERSONAL_DATA.md s.4.3).
const (
	customerExchange   = "customer.events"
	erasureQueue       = "q.shopping-cart.customer.erasure"
	evtCustomerDeleted = "evt.customer.deleted"
)

// defaultOutboxRetention is how long a published outbox row is kept (for diagnosis and replay)
// unless SHOPPING_CART_OUTBOX_RETENTION says otherwise.
const defaultOutboxRetention = 7 * 24 * time.Hour

// Retention settings (docs/architecture/PERSONAL_DATA.md s.3.7 and 4.5 item 4).
const (
	envCartGrace       = "SHOPPING_CART_ABANDONED_GRACE"
	envPruneInterval   = "SHOPPING_CART_PRUNE_INTERVAL"
	envPruneBatch      = "SHOPPING_CART_PRUNE_BATCH"
	envPruneMax        = "SHOPPING_CART_PRUNE_MAX_PER_PASS"
	envLedgerRetention = "ERASURE_LEDGER_RETENTION"

	// defaultCartGrace is how long a cart is kept after it was last valid or edited (a recommendation
	// until the owner decides, see the board task real-shopping-cart-retention-owner-decision).
	defaultCartGrace     = 7 * 24 * time.Hour
	defaultPruneInterval = time.Hour
	defaultPruneBatch    = 500
	// defaultPruneMax caps the carts one pass deletes, so the first pass on a large backlog ends.
	defaultPruneMax = 10000
	// minLedgerRetention is the floor of the ledger retention: never under 90 days (PERSONAL_DATA.md 4.5 item 4).
	minLedgerRetention = 90 * 24 * time.Hour
)

// retentionSettings is the configuration of the retention job.
type retentionSettings struct {
	cartGrace, ledgerRetention, interval time.Duration
	batch, maxPerPass                    int
}

// loadRetention reads the retention job's settings. The ledger retention is optional: unset (zero)
// keeps the ledger rows, and a value under the floor is a startup error, as in Customer Management.
func loadRetention(getEnv func(string) string) (retentionSettings, error) {
	var s retentionSettings
	var err error
	if s.cartGrace, err = envconfig.PositiveDuration(envCartGrace, getEnv(envCartGrace), defaultCartGrace, "168h"); err != nil {
		return s, err
	}
	if s.interval, err = envconfig.PositiveDuration(envPruneInterval, getEnv(envPruneInterval), defaultPruneInterval, "1h"); err != nil {
		return s, err
	}
	if s.batch, err = envconfig.IntAtLeast(envPruneBatch, getEnv(envPruneBatch), defaultPruneBatch, 1); err != nil {
		return s, err
	}
	if s.maxPerPass, err = envconfig.IntAtLeast(envPruneMax, getEnv(envPruneMax), defaultPruneMax, 1); err != nil {
		return s, err
	}
	if s.ledgerRetention, err = envconfig.NonNegativeDuration(envLedgerRetention, getEnv(envLedgerRetention), 0, "2880h"); err != nil {
		return s, err
	}
	if s.ledgerRetention > 0 && s.ledgerRetention < minLedgerRetention {
		return s, fmt.Errorf("%s %s is under the floor of %s (PERSONAL_DATA.md 4.5): at least the backup retention plus 30 days, never under 90 days", envLedgerRetention, s.ledgerRetention, minLedgerRetention)
	}
	return s, nil
}

// defaultHealthPort is the probe server's port unless HTTP_PORT says otherwise; a variable so
// tests can point it at their sentinel port.
var defaultHealthPort = "8080"

// portOf returns the probe server's port: HTTP_PORT, or the default when unset. It must be an
// integer in 1-65535: 0 would let the kernel pick a port nothing can probe, and a non-numeric
// value only fails at bind time. Tests that need a kernel-assigned port rewrite the address in
// the listenProbes seam; the configuration never admits 0.
func portOf(getEnv func(string) string) (string, error) {
	return httpport.Resolve(getEnv("HTTP_PORT"), defaultHealthPort)
}

// Values of CART_PRICING_SOURCE.
const (
	pricingSourceInline  = "inline"  // the cart prices items itself (qualification session, product_prices)
	pricingSourcePricing = "pricing" // the Pricing service prices the cart (cmd.cart.price.update)
)

// pricingOptions maps CART_PRICING_SOURCE to the manage-items options. Unset means inline: the
// cart keeps pricing items itself until Pricing is deployed (it is not in every environment), so a
// release of this service never leaves a cart unpriced. A value that is neither is a startup
// error rather than silently one of them.
func pricingOptions(value string) ([]usecase.Option, error) {
	switch value {
	case "", pricingSourceInline:
		return nil, nil
	case pricingSourcePricing:
		return []usecase.Option{usecase.WithExternalPricing()}, nil
	}
	return nil, fmt.Errorf("CART_PRICING_SOURCE must be %q or %q, got %q", pricingSourceInline, pricingSourcePricing, value)
}

// configuratorOptions maps CART_CONFIGURATOR_URL to the manage-items options. Unset or empty means
// no configuration check: the cart runs without the Product Configurator (it is not in every
// environment, and a release of this service must not make every add depend on it). Once set, the
// check is mandatory and fails closed. A value that is not an absolute http(s) URL is a startup
// error: ignoring it would silently turn the check off.
func configuratorOptions(value string, timeout time.Duration) ([]usecase.Option, error) {
	if value == "" {
		return nil, nil
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("CART_CONFIGURATOR_URL must be an absolute http(s) URL, got %q", value)
	}
	return []usecase.Option{usecase.WithConfigurationChecker(configurator.NewClient(value, timeout))}, nil
}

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
	port, err := portOf(getEnv)
	if err != nil {
		return err
	}
	retention, err := envconfig.PositiveDuration("SHOPPING_CART_OUTBOX_RETENTION", getEnv("SHOPPING_CART_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
	}

	retentionCfg, err := loadRetention(getEnv)
	if err != nil {
		return err
	}

	pricingSource := getEnv("CART_PRICING_SOURCE")
	pricingOpts, err := pricingOptions(pricingSource)
	if err != nil {
		return err
	}

	configuratorURL := getEnv("CART_CONFIGURATOR_URL")
	configuratorOpts, err := configuratorOptions(configuratorURL, configurator.DefaultTimeout)
	if err != nil {
		return err
	}
	pricingOpts = append(pricingOpts, configuratorOpts...)

	// The erasure keys: without ERASURE_REF_KEY the service does not start, unless APP_ENV is one of
	// dev, development, test or local (then the public development key is used and a warning logged).
	erasureKeys, err := erasure.LoadConsumerKeys(getEnv)
	if err != nil {
		return err
	}

	// 2. Database Connection
	db, err := openDB(dbURL, getEnv)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	// Close the pool when run returns, so repeated runs in one process (tests) do not exhaust
	// the database's connection limit. DB() cannot fail for the postgres driver's *sql.DB pool.
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()

	// 3. Database Migrations
	m, err := migrate.New(
		"file://internal/infrastructure/postgres/migrations",
		dbURL,
	)
	if err != nil {
		return fmt.Errorf("failed to initialize migrations: %w", err)
	}
	defer func() { _, _ = m.Close() }()
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return fmt.Errorf("failed to run migrations: %w", err)
	}
	slog.Info("database migrations applied successfully")
	slog.Info("Cart pricing source", "source", pricingSource, "externalPricing", pricingSource == pricingSourcePricing)
	slog.Info("Cart configuration check", "enabled", configuratorURL != "")

	// 4. Infrastructure (RabbitMQ)
	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	// 5. Layers
	repo := repository.NewCartRepository(db, repository.WithErasureKeys(erasureKeys))
	eraser := repository.NewEraser(db, erasureKeys, retention)

	// 5.1 Create RPC client for qualification service
	rpcClient, err := newRPCClient(rabbitURL, rabbitmq.WithConnectionName(rpcConnectionName), rabbitmq.WithReplyQueue(rabbitmq.DirectReplyToQueue), rabbitmq.WithLogger(logger))
	if err != nil {
		return fmt.Errorf("failed to create RPC client: %w", err)
	}
	defer func() { _ = rpcClient.Close() }()

	qualRPCClient := rpc.NewQualificationClient(rpcClient)
	qualClient := rpc.NewQualificationClientAdapter(qualRPCClient)

	manageUC := usecase.NewManageItemsUseCase(repo, qualClient, pricingOpts...)
	syncUC := usecase.NewSyncCatalogUseCase(repo)
	priceUC := usecase.NewUpdatePriceUseCase(repo)

	// Inject repo and pub for RPC
	h := handler.NewCartHandler(manageUC, priceUC, syncUC, repo, pub)
	// A cmd.cart.item.add the cart gives up on is reported to its user (evt.cart.item.add_failed).
	addFailureHook := handler.NewAddFailureHook(usecase.NewReportAddFailureUseCase(repository.NewEventStore(db, repository.WithErasureKeys(erasureKeys))))

	// 6. Workers
	outboxWorker := worker.NewOutboxWorker(db, pub, "ex.domain.commerce")

	// 7. Listeners (commands, catalog replication, RPC queries). They run on the broker
	// connection and die with it: the shared consumer's delivery loop ends silently and never
	// resubscribes. The supervisor builds them on the first connection and rebuilds them on
	// every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		var consumers []rabbitmq.Consumer
		stop := func() {
			for _, c := range consumers {
				_ = c.Close()
			}
		}

		consumer, err := newConsumerFunc(conn, "ex.domain.commerce", "q.cart.commands", rabbitmq.WithMessageTimeout(30*time.Second), rabbitmq.WithDeadLetterHook(addFailureHook))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer: %w", err)
		}
		consumers = append(consumers, consumer)

		if err := consumer.Subscribe(rabbitmq.CmdCartItemAdd, h.HandleAddItem); err != nil {
			stop()
			return nil, fmt.Errorf("failed to subscribe cmds: %w", err)
		}

		if err := consumer.Subscribe(rabbitmq.CmdCartItemRemove, h.HandleRemoveItem); err != nil {
			stop()
			return nil, fmt.Errorf("failed to subscribe remove cmd: %w", err)
		}

		if err := consumer.Subscribe(rabbitmq.CmdCartPriceUpdate, h.HandleUpdatePrice); err != nil {
			stop()
			return nil, fmt.Errorf("failed to subscribe price update cmd: %w", err)
		}

		catalogConsumer, err := newConsumerFunc(conn, "catalog_events", "q.cart.catalog.sync", rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			stop()
			return nil, fmt.Errorf("failed to create catalog consumer: %w", err)
		}
		consumers = append(consumers, catalogConsumer)

		if err := catalogConsumer.Subscribe("evt.catalog.offering.#", h.HandleCatalogEvent); err != nil {
			stop()
			return nil, fmt.Errorf("failed to subscribe catalog events: %w", err)
		}

		rpcConsumer, err := newConsumerFunc(conn, "ex.domain.commerce", "q.cart.rpc.v2", rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			stop()
			return nil, fmt.Errorf("failed to create rpc consumer: %w", err)
		}
		consumers = append(consumers, rpcConsumer)

		if err := rpcConsumer.Subscribe("query.cart.session.get", h.HandleGetCart); err != nil {
			stop()
			return nil, fmt.Errorf("failed to subscribe rpc: %w", err)
		}

		if err := rpcConsumer.Subscribe(rabbitmq.QueryCartGet, h.HandleGetCart); err != nil {
			stop()
			return nil, fmt.Errorf("failed to subscribe query.cart.get rpc: %w", err)
		}

		// evt.customer.deleted: erase the customer's carts, audit rows and outbox rows in one
		// transaction. A malformed body is dead-lettered without retries, a database failure is retried.
		erasureConsumer, err := newConsumerFunc(conn, customerExchange, erasureQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			stop()
			return nil, fmt.Errorf("failed to create erasure consumer: %w", err)
		}
		consumers = append(consumers, erasureConsumer)

		if err := erasureConsumer.Subscribe(evtCustomerDeleted, erasure.Handler(eraser.EraseCustomer)); err != nil {
			stop()
			return nil, fmt.Errorf("failed to subscribe %s: %w", evtCustomerDeleted, err)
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

	// Probe server: /healthz is liveness (no dependencies), /readyz and /health report the
	// database and the supervisor's current broker connection.
	probes, err := listenProbes(":"+port, health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler())
	if err != nil {
		return fmt.Errorf("failed to start health server: %w", err)
	}
	defer probes.Close()

	// 10. Start
	// Run waits for the worker and the pruner before returning, so no tick is left running against the
	// pool or the publisher closed by the defers above (deferred last, run first).
	outboxDone, prunerDone, retentionDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(outboxDone)
		runOutbox(ctx, outboxWorker)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(ctx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()
	if retentionCfg.ledgerRetention == 0 {
		slog.Warn("ERASURE_LEDGER_RETENTION is not set: the erased_customers ledger is kept for ever; set at least the backup retention plus 30 days (PERSONAL_DATA.md 4.5)")
	}
	go func() {
		defer close(retentionDone)
		runRetention(ctx, worker.NewRetentionJob(repository.NewRetention(db), retentionCfg.cartGrace, retentionCfg.ledgerRetention, retentionCfg.batch, retentionCfg.maxPerPass, retentionCfg.interval))
	}()
	defer func() { <-outboxDone; <-prunerDone; <-retentionDone }()

	slog.Info("Shopping Cart Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}

// openDB opens the database and bounds its connection pool from the DB_* environment
// (pkg/dbpool).
func openDB(dsn string, getEnv func(string) string) (*gorm.DB, error) {
	return gormpool.Open(gormPostgres.Open(dsn), getEnv)
}
