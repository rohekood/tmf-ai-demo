// Command server runs the Service Catalog Management service: the TMF633 ServiceSpecification
// REST API over PostgreSQL, with the probe endpoints on the same port, and the relay that
// publishes its transactional outbox to RabbitMQ.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	gormPostgres "gorm.io/driver/postgres"

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/envconfig"
	"tmf/pkg/httpport"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-catalog/internal/adapter/handler"
	"tmf/services/service-catalog/internal/adapter/health"
	"tmf/services/service-catalog/internal/adapter/httpserver"
	"tmf/services/service-catalog/internal/adapter/publisher"
	"tmf/services/service-catalog/internal/adapter/repository"
	"tmf/services/service-catalog/internal/adapter/worker"
	"tmf/services/service-catalog/internal/usecase"
)

const (
	// eventsExchange is the topic exchange the events are published to (declared in
	// scripts/rabbitmq/definitions.json; no queue is bound to it until a consumer needs one).
	eventsExchange = "ex.domain.service"
	// publisherConnectionName is the name the relay's connection shows in the broker's management UI.
	publisherConnectionName = "tmf-service-catalog-publisher"
)

// Seams for tests: the process exit, the migration run, the listener and the broker publisher, so
// run's failure paths can be reached without breaking a live database, the port can be
// kernel-assigned and no broker is needed.
var (
	exit         = os.Exit
	migrate      = repository.Migrate
	listen       = httpserver.Listen
	newPublisher = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
)

// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test can
// observe it. outboxPruneInterval is how often it looks, a variable so a test can shorten it.
var (
	runOutboxPruner     = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	outboxPruneInterval = time.Hour
)

// defaultOutboxRetention is how long a published outbox row is kept (for diagnosis and replay)
// unless SERVICE_CATALOG_OUTBOX_RETENTION says otherwise.
const defaultOutboxRetention = 7 * 24 * time.Hour

// defaultPort is the HTTP port unless HTTP_PORT says otherwise; a variable so tests can point it
// at their sentinel port.
var defaultPort = "8080"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Getenv); err != nil {
		slog.Error("Fatal error", "error", err)
		exit(1)
	}
}

// run wires the service and blocks until ctx is cancelled. It returns an error instead of
// exiting so every startup failure path is testable. Configuration comes from the environment:
// DB_URL and RABBITMQ_URL (both required), HTTP_PORT (default 8080),
// SERVICE_CATALOG_OUTBOX_RETENTION (default 168h) and the DB_* pool settings of pkg/dbpool.
func run(ctx context.Context, getEnv func(string) string) error {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return errors.New("DB_URL environment variable is required")
	}
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		return errors.New("RABBITMQ_URL environment variable is required")
	}
	retention, err := envconfig.PositiveDuration("SERVICE_CATALOG_OUTBOX_RETENTION", getEnv("SERVICE_CATALOG_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
	}
	// The port must be an integer in 1-65535: 0 would let the kernel pick a port nothing can
	// reach. Tests that need a kernel-assigned port rewrite the address in the listen seam.
	port, err := httpport.Resolve(getEnv("HTTP_PORT"), defaultPort)
	if err != nil {
		return err
	}

	db, err := gormpool.Open(gormPostgres.Open(dbURL), getEnv, repository.GormConfig())
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	// DB() cannot fail for the postgres driver's *sql.DB pool.
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()

	if err := migrate(dbURL); err != nil {
		return err
	}
	slog.Info("database migrations applied successfully")

	// The publisher dials and redials its own connection, so publishing resumes after a broker
	// connection loss; the events wait in outbox_events meanwhile.
	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	repo := repository.NewSpecificationRepo(db)
	uc := usecase.NewSpecificationUseCase(repo, repository.NewTransactionManager(db), publisher.NewOutboxPublisher())

	mux := http.NewServeMux()
	handler.New(uc).Register(mux)
	health.New(sqlDB.PingContext).Register(mux)

	srv, err := listen(":"+port, handler.Middleware(mux, slog.Default()))
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	// Run waits for the relay before returning, so no tick is left running against the pool or the
	// publisher closed by the defers above (deferred last, run first).
	outboxDone, prunerDone := make(chan struct{}), make(chan struct{})
	outboxWorker := worker.NewOutboxWorker(db, pub, eventsExchange)
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(ctx)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(ctx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()
	defer func() { <-outboxDone; <-prunerDone }()

	slog.Info("Service Catalog Management Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
