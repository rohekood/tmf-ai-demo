package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"

	amqp "github.com/rabbitmq/amqp091-go"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/envconfig"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/product-catalog-management/internal/adapter/handler"
	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/adapter/worker"
	"tmf/services/product-catalog-management/internal/usecase/catalog"
	"tmf/services/product-catalog-management/internal/usecase/category"
	"tmf/services/product-catalog-management/internal/usecase/offering"
	"tmf/services/product-catalog-management/internal/usecase/specification"
)

// Seams for tests: production wiring uses the real implementations, tests substitute them to
// reach failure paths a healthy broker or database cannot produce.
var (
	exit               = os.Exit
	dialRabbit         = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	rabbitRetryDelay   = 2 * time.Second
	migrationsSource   = "file://internal/adapter/repository/migrations"
	newSharedPublisher = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
	newConsumerFunc = rabbitmq.NewConsumerWithConnection
	// listenProbes binds the probe server; tests wrap it to learn the port the kernel assigned,
	// instead of probing for a free port and racing other processes for it.
	listenProbes = health.Listen
	// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test
	// can observe it. outboxPruneInterval is how often it looks, a variable so a test can
	// shorten it.
	runOutboxPruner     = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	outboxPruneInterval = time.Hour
)

// defaultOutboxRetention is how long a published outbox row is kept (for diagnosis and replay)
// unless PRODUCT_CATALOG_MANAGEMENT_OUTBOX_RETENTION says otherwise.
const defaultOutboxRetention = 7 * 24 * time.Hour

// defaultHealthPort is the probe server's port unless HTTP_PORT says otherwise.
const defaultHealthPort = "8080"

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-product-catalog-management"
	publisherConnectionName = "tmf-product-catalog-management-publisher"
)

func getenvDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// healthPort returns the probe server's port: HTTP_PORT, or the default when unset. It must be an
// integer in 1-65535: 0 would let the kernel pick a port nothing can probe, and a non-numeric
// value only fails at bind time. Tests that need a kernel-assigned port rewrite the address in
// the listenProbes seam; the configuration never admits 0.
func healthPort() (string, error) {
	return httpport.Resolve(os.Getenv("HTTP_PORT"), defaultHealthPort)
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, logger); err != nil {
		logger.Error("Product Catalog Management Service failed", "error", err)
		stop()
		exit(1)
	}
}

// openDB opens the database and bounds its connection pool from the DB_* environment
// (pkg/dbpool).
func openDB(dsn string) (*gorm.DB, error) {
	return gormpool.Open(postgres.Open(dsn), os.Getenv, &gorm.Config{TranslateError: true})
}

// run wires the service and blocks until ctx is cancelled. It returns an error instead of
// exiting so every startup failure path is testable.
func run(ctx context.Context, logger *slog.Logger) error {
	// 1. Config
	dbDSN := getenvDefault("POSTGRES_URL", "host=localhost user=postgres password=postgres dbname=tmf port=5432 sslmode=disable")
	rabbitURL := getenvDefault("RABBITMQ_URL", "amqp://guest:guest@localhost:5672/")
	port, err := healthPort()
	if err != nil {
		return err
	}
	retention, err := envconfig.PositiveDuration("PRODUCT_CATALOG_MANAGEMENT_OUTBOX_RETENTION", os.Getenv("PRODUCT_CATALOG_MANAGEMENT_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
	}

	// 2. Database
	db, err := openDB(dbDSN)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}

	// Database Migrations
	logger.Info("Running database migrations...")
	m, err := migrate.New(
		migrationsSource,
		dbDSN,
	)
	if err != nil {
		return fmt.Errorf("failed to initialize migrations: %w", err)
	}

	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return fmt.Errorf("failed to run migrations: %w", err)
	}
	logger.Info("Database migrations applied successfully")

	// 3. RabbitMQ
	var conn *amqp.Connection
	for i := range 10 {
		conn, err = dialRabbit(rabbitURL)
		if err == nil {
			break
		}
		logger.Warn("Failed to connect to RabbitMQ, retrying in 2s...", "error", err, "attempt", i+1)
		time.Sleep(rabbitRetryDelay)
	}
	if err != nil {
		return fmt.Errorf("failed to connect to RabbitMQ after retries: %w", err)
	}

	// 4. Init Adapters (Repositories)
	catalogRepo := repository.NewCatalogRepo(db)
	categoryRepo := repository.NewCategoryRepo(db)
	specRepo := repository.NewProductSpecificationRepo(db)
	offeringRepo := repository.NewProductOfferingRepo(db)

	// 5. Init Publisher & Transaction Manager
	// Create shared Publisher from pkg/rabbitmq. It dials and redials its own connection, so
	// publishes (events, RPC replies) resume after a broker connection loss; a publisher on
	// the consumers' connection cannot.
	sharedPublisher, err := newSharedPublisher(rabbitURL)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("failed to initialize shared rabbitmq publisher: %w", err)
	}
	defer func() { _ = sharedPublisher.Close() }()
	// Wrap it in adapter
	rabbitPublisher := publisher.NewRabbitMQPublisher(sharedPublisher, "catalog_events")

	tm := repository.NewTransactionManager(db)
	outboxPublisher := publisher.NewOutboxPublisher(db)
	outboxWorker := worker.NewOutboxWorker(db, rabbitPublisher)

	// 6. Init UseCases (Injecting tm and outboxPublisher)
	createCatalogUC := catalog.NewCreateCatalog(catalogRepo, outboxPublisher, tm)
	updateCatalogUC := catalog.NewUpdateCatalogUseCase(catalogRepo, outboxPublisher, tm)
	deleteCatalogUC := catalog.NewDeleteCatalogUseCase(catalogRepo, outboxPublisher, tm)
	listCatalogsUC := catalog.NewListCatalogs(catalogRepo)
	getCatalogUC := catalog.NewGetCatalog(catalogRepo)

	createCategoryUC := category.NewCreateCategory(categoryRepo, outboxPublisher, tm)
	updateCategoryUC := category.NewUpdateCategoryUseCase(categoryRepo, outboxPublisher, tm)
	deleteCategoryUC := category.NewDeleteCategoryUseCase(categoryRepo, outboxPublisher, tm)
	getCategoryUC := category.NewGetCategory(categoryRepo)
	listCategoriesUC := category.NewListCategories(categoryRepo)

	createProductSpecificationUC := specification.NewCreateProductSpecification(specRepo, outboxPublisher, tm)
	updateProductSpecificationUC := specification.NewUpdateProductSpecificationUseCase(specRepo, outboxPublisher, tm)
	deleteProductSpecificationUC := specification.NewDeleteProductSpecificationUseCase(specRepo, outboxPublisher, tm)
	getProductSpecificationUC := specification.NewGetProductSpecification(specRepo)
	listProductSpecificationsUC := specification.NewListProductSpecifications(specRepo)

	// Inject TM into CreateProductOffering
	createProductOfferingUC := offering.NewCreateProductOffering(offeringRepo, specRepo, outboxPublisher, tm)
	updateProductOfferingUC := offering.NewUpdateProductOfferingUseCase(offeringRepo, specRepo, outboxPublisher, tm)
	deleteProductOfferingUC := offering.NewDeleteProductOfferingUseCase(offeringRepo, outboxPublisher, tm)
	getProductOfferingUC := offering.NewGetProductOffering(offeringRepo, specRepo, categoryRepo)
	listProductOfferingsUC := offering.NewListProductOfferings(offeringRepo)
	republishOfferingsUC := offering.NewRepublishProductOfferingsUseCase(offeringRepo, outboxPublisher, tm)

	// 7. Init Handlers
	rabbitHandler := handler.NewRabbitMQHandler(
		sharedPublisher,
		createCatalogUC,
		updateCatalogUC,
		deleteCatalogUC,
		listCatalogsUC,
		getCatalogUC,
		createCategoryUC,
		updateCategoryUC,
		deleteCategoryUC,
		getCategoryUC,
		listCategoriesUC,
		createProductSpecificationUC,
		updateProductSpecificationUC,
		deleteProductSpecificationUC,
		getProductSpecificationUC,
		listProductSpecificationsUC,
		createProductOfferingUC,
		updateProductOfferingUC,
		deleteProductOfferingUC,
		getProductOfferingUC,
		listProductOfferingsUC,
	).WithRepublishOfferings(republishOfferingsUC)

	// 7.2 Init RPC Handler for pricing queries
	rpcHandler := handler.NewCatalogRPCHandler(offeringRepo, sharedPublisher, logger)

	// 7.3 The consumers (CRUD commands, queries, pricing RPC) run on the broker connection and
	// die with it: the shared consumer's delivery loop ends silently and never resubscribes.
	// The supervisor builds them on the first connection and rebuilds them on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		var consumers []rabbitmq.Consumer
		stop := func() {
			for _, c := range consumers {
				_ = c.Close()
			}
		}
		consume := func(queue, what string, opts ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
			c, err := newConsumerFunc(conn, "catalog_events", queue, opts...)
			if err != nil {
				stop()
				return nil, fmt.Errorf("failed to create %s consumer: %w", what, err)
			}
			consumers = append(consumers, c)
			return c, nil
		}

		cmdConsumer, err := consume("catalog_commands", "command")
		if err != nil {
			return nil, err
		}
		queryConsumer, err := consume("catalog_queries", "query")
		if err != nil {
			return nil, err
		}

		if err := rabbitHandler.BindHandlers(cmdConsumer, queryConsumer); err != nil {
			stop()
			return nil, fmt.Errorf("failed to bind CRUD handlers: %w", err)
		}

		rpcConsumer, err := consume("catalog_rpc_queue", "RPC", rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, err
		}

		if err := rpcHandler.BindRPCHandlers(rpcConsumer); err != nil {
			stop()
			return nil, fmt.Errorf("failed to bind RPC handlers: %w", err)
		}
		return stop, nil
	}
	sup, err := rabbitmq.Supervise(conn, func() (*amqp.Connection, error) { return dialRabbit(rabbitURL) }, setup,
		rabbitmq.WithSuperviseRetryDelay(rabbitRetryDelay))
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() { _ = sup.Close() }()

	// 8. Probe server: /healthz is liveness (no dependencies), /readyz and /health report the
	// database and the supervisor's current broker connection.
	// DB() cannot fail for the postgres driver's *sql.DB pool.
	sqlDB, _ := db.DB()
	probes, err := listenProbes(":"+port, health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler())
	if err != nil {
		return fmt.Errorf("failed to start health server: %w", err)
	}
	defer probes.Close()

	// 9. Start
	go outboxWorker.Start(ctx)
	// The pruner stops with ctx; run waits for it so no pass is left running against the pool
	// the process is about to drop.
	prunerDone := make(chan struct{})
	go func() {
		defer close(prunerDone)
		runOutboxPruner(ctx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()
	defer func() { <-prunerDone }()

	logger.Info("Product Catalog Management Service Started")

	// 10. Graceful shutdown: cleanup happens via defers once ctx is cancelled.
	<-ctx.Done()
	logger.Info("Shutting down...")
	return nil
}
