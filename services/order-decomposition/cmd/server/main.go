package main

import (
	"context"
	"fmt"
	"log/slog"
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
	"tmf/services/order-decomposition/internal/adapter/catalogclient"
	"tmf/services/order-decomposition/internal/adapter/handler"
	"tmf/services/order-decomposition/internal/adapter/repository"
	"tmf/services/order-decomposition/internal/adapter/worker"
	"tmf/services/order-decomposition/internal/core/ports"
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
// bound to it, the exchange it publishes the service-order command to and consumes the service
// catalog's specification events from (with the queue bound to those keys): all provisioned in
// scripts/rabbitmq/definitions.json.
const (
	orderExchange   = "ex.domain.order"
	decomposeQueue  = "q.order.decomposition"
	serviceExchange = "ex.domain.service"
	catalogQueue    = "q.order.decomposition.catalog"
)

// The service catalog's specification events (services/service-catalog docs, section 6).
const (
	evtSpecificationCreated = "evt.service.specification.created"
	evtSpecificationUpdated = "evt.service.specification.updated"
	evtSpecificationDeleted = "evt.service.specification.deleted"
)

// The GDPR erasure consumer (docs/architecture/PERSONAL_DATA.md s.4.3): evt.customer.deleted on the
// exchange customer.events, on the service's own durable queue (a queue per service, so one
// service's failure never blocks another's erasure) named by ORDER_DECOMPOSITION_ERASURE_QUEUE,
// normally q.order-decomposition.customer.erasure, with its dead-letter exchange and DLQ in
// scripts/rabbitmq/definitions.json. It is off while the variable is unset: the chart and compose
// must provision ERASURE_REF_KEY and the queue first (services/order-decomposition/docs/ARCHITECTURE.md,
// "GDPR erasure"), because the broker declares queues passively and a queue missing there would
// stop the consumers.
const (
	erasureQueueEnv    = "ORDER_DECOMPOSITION_ERASURE_QUEUE"
	erasureExchange    = "customer.events"
	evtCustomerDeleted = "evt.customer.deleted"
)

// orderMaxRetries is how often a failed order-completed delivery is retried (backoff 500ms
// doubling: about two minutes in all) before it is dead-lettered. The default of three retries
// (3.5s) would dead-letter orders for a replica of the catalog that is still being loaded.
const orderMaxRetries = 8

// defaultCatalogURL is the service catalog of a local stack (docker compose publishes it on 8083);
// SERVICE_CATALOG_URL says where it is otherwise.
const defaultCatalogURL = "http://localhost:8083"

// defaultCatalogResyncInterval is how often the catalog replica is reconciled with the service
// catalog's REST listing (ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL).
const defaultCatalogResyncInterval = 10 * time.Minute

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
	// newCatalogSource builds the reader of the service catalog's REST API (the initial load).
	newCatalogSource = func(url string) ports.CatalogSource { return catalogclient.New(url) }
	// catalogRetryDelay is the pause between attempts to load the replica of an unreachable catalog.
	catalogRetryDelay = 5 * time.Second
	runOutbox         = func(ctx context.Context, w *worker.OutboxWorker) { w.Start(ctx) }
	runOutboxPruner   = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	newConsumerFunc   = rabbitmq.NewConsumerWithConnection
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

// loadCatalog does the initial load of the catalog replica, retrying every delay while the
// catalog is unreachable, until it succeeds or ctx ends. Orders that arrive meanwhile are
// retried by the consumer (domain.ErrCatalogNotLoaded).
func loadCatalog(ctx context.Context, uc ports.CatalogSyncUseCase, delay time.Duration) {
	for {
		err := uc.EnsureLoaded(ctx)
		if err == nil {
			return
		}
		slog.Warn("service catalog replica not loaded, retrying", "error", err, "retryIn", delay.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// resyncCatalog reconciles the replica with the catalog's REST listing every interval until ctx
// ends: an event lost (purged queue) or dead-lettered would otherwise leave a stale rule until the
// replica is cleared by hand. A failed pass is logged and repeated at the next tick.
func resyncCatalog(ctx context.Context, uc ports.CatalogSyncUseCase, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := uc.Resync(ctx); err != nil {
				slog.Warn("service catalog replica resync failed", "error", err, "retryIn", interval.String())
			}
		}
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
	outboxRetention, err := envconfig.PositiveDuration("ORDER_DECOMPOSITION_OUTBOX_RETENTION", getEnv("ORDER_DECOMPOSITION_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
	}
	resyncInterval, err := envconfig.PositiveDuration("ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL", getEnv("ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL"), defaultCatalogResyncInterval, "10m")
	if err != nil {
		return err
	}
	// With the erasure consumer on, the erasure keys are required: without ERASURE_REF_KEY the
	// service does not start, unless APP_ENV is one of dev, development, test or local (then the
	// public development key is used and a warning logged).
	erasureQueue := getEnv(erasureQueueEnv)
	var erasureKeys *erasure.Keys
	var repoOpts []repository.Option
	if erasureQueue != "" {
		if erasureKeys, err = erasure.LoadConsumerKeys(getEnv); err != nil {
			return err
		}
		repoOpts = append(repoOpts, repository.WithErasureKeys(erasureKeys))
	} else {
		slog.Warn(erasureQueueEnv + " is not set: evt.customer.deleted is not consumed, a deleted customer's decompositions are not anonymised")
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
	catalogURL := getEnv("SERVICE_CATALOG_URL")
	if catalogURL == "" {
		catalogURL = defaultCatalogURL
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
	repo := repository.NewRepository(db, repoOpts...)
	catalogStore := repository.NewCatalogStore(db)
	uc := usecase.NewDecompositionUseCase(repo, catalogStore)
	events := handler.NewEventHandler(uc)
	catalogSync := usecase.NewCatalogSyncUseCase(catalogStore, newCatalogSource(catalogURL))
	catalogEvents := handler.NewCatalogHandler(catalogSync)

	// 6. Workers
	outboxWorker := worker.NewOutboxWorker(db, pub, serviceExchange)
	outboxPruner := outbox.NewPruner(repo, outboxRetention, outboxPruneInterval)

	// 7. Listener. It runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		orders, err := newConsumerFunc(conn, orderExchange, decomposeQueue,
			rabbitmq.WithMessageTimeout(30*time.Second), rabbitmq.WithMaxRetries(orderMaxRetries))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", decomposeQueue, err)
		}
		for _, sub := range []struct {
			key    string
			handle rabbitmq.ConsumerHandler
		}{
			{rabbitmq.EvtOrderManagementCompleted, events.HandleOrderCompleted},
			{rabbitmq.EvtOrderManagementTerminationRequested, events.HandleTerminationRequested},
		} {
			if err := orders.Subscribe(sub.key, sub.handle); err != nil {
				_ = orders.Close()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", decomposeQueue, sub.key, err)
			}
		}
		specs, err := newConsumerFunc(conn, serviceExchange, catalogQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = orders.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", catalogQueue, err)
		}
		closeAll := func() { _ = orders.Close(); _ = specs.Close() }
		for _, sub := range []struct {
			key    string
			handle rabbitmq.ConsumerHandler
		}{
			{evtSpecificationCreated, catalogEvents.HandleSpecificationChanged},
			{evtSpecificationUpdated, catalogEvents.HandleSpecificationChanged},
			{evtSpecificationDeleted, catalogEvents.HandleSpecificationDeleted},
		} {
			if err := specs.Subscribe(sub.key, sub.handle); err != nil {
				closeAll()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", catalogQueue, sub.key, err)
			}
		}
		if erasureKeys != nil {
			// evt.customer.deleted: anonymise the customer's decompositions, redact the audit rows and
			// scrub the outbox rows in one transaction. A malformed body is dead-lettered without
			// retries, a database failure is retried.
			eraser := repository.NewEraser(sqlDB, erasureKeys, outboxRetention)
			erasing, err := newConsumerFunc(conn, erasureExchange, erasureQueue, rabbitmq.WithMessageTimeout(30*time.Second))
			if err != nil {
				closeAll()
				return nil, fmt.Errorf("failed to create consumer %s: %w", erasureQueue, err)
			}
			closeAll = func() { _ = orders.Close(); _ = specs.Close(); _ = erasing.Close() }
			if err := erasing.Subscribe(evtCustomerDeleted, erasure.Handler(eraser.EraseCustomer)); err != nil {
				closeAll()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", erasureQueue, evtCustomerDeleted, err)
			}
		}
		return closeAll, nil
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
	probes, err := listenProbes(":"+port, health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler())
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer probes.Close()

	// 8. Start. Run waits for the workers before returning, so no tick is left running against
	// the pool or the publisher closed by the defers above (deferred last, run first).
	outboxDone, outboxPrunerDone, catalogDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(catalogDone)
		loadCatalog(ctx, catalogSync, catalogRetryDelay)
		resyncCatalog(ctx, catalogSync, resyncInterval)
	}()
	go func() {
		defer close(outboxDone)
		runOutbox(ctx, outboxWorker)
	}()
	go func() {
		defer close(outboxPrunerDone)
		runOutboxPruner(ctx, outboxPruner)
	}()
	defer func() { <-outboxDone; <-outboxPrunerDone; <-catalogDone }()

	slog.Info("Order Decomposition Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
