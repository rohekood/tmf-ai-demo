// Command server runs the Billing and Invoicing service: the bill run that turns the charges
// Rating recorded on a billing account into a TMF678 CustomerBill, and the read API of the bills,
// with the probes on one port, and the relay that publishes its transactional outbox (evt.bill.issued)
// to RabbitMQ.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	gormPostgres "gorm.io/driver/postgres"

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/envconfig"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/adapter/handler"
	"tmf/services/billing-invoicing/internal/adapter/publisher"
	"tmf/services/billing-invoicing/internal/adapter/ratingclient"
	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/adapter/worker"
	"tmf/services/billing-invoicing/internal/usecase"
)

const (
	// ratingTimeout bounds each request to Rating.
	ratingTimeout = 15 * time.Second
	// eventsExchange is the topic exchange the events are published to (declared in
	// scripts/rabbitmq/definitions.json, with the queue the bill event is bound to).
	eventsExchange = "ex.domain.billing"
	// publisherConnectionName is the name the relay's connection shows in the broker's management UI.
	publisherConnectionName = "tmf-billing-invoicing-publisher"
	// defaultOutboxRetention is how long a published outbox row is kept, unless
	// BILLING_INVOICING_OUTBOX_RETENTION says otherwise.
	defaultOutboxRetention = 7 * 24 * time.Hour
)

// Seams for tests: the process exit, the migration run, the HTTP bind and the broker publisher, so
// run's failure paths can be reached without breaking a live dependency, the port can be
// kernel-assigned and no broker is needed.
var (
	exit         = os.Exit
	migrate      = repository.Migrate
	listen       = health.Listen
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
// DB_URL, RATING_URL (the base URL of the Rating service) and RABBITMQ_URL (all required),
// HTTP_PORT (default 8080), BILLING_INVOICING_OUTBOX_RETENTION (how long published outbox rows are
// kept, default 168h) and the DB_* pool settings of pkg/dbpool. The broker is only written to, by
// the outbox relay: a bill run never waits for it.
func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return errors.New("DB_URL environment variable is required")
	}
	ratingURL := getEnv("RATING_URL")
	if ratingURL == "" {
		return errors.New("RATING_URL environment variable is required")
	}
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		return errors.New("RABBITMQ_URL environment variable is required")
	}
	if u, err := url.Parse(ratingURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("RATING_URL must be an http(s) URL")
	}
	retention, err := envconfig.PositiveDuration("BILLING_INVOICING_OUTBOX_RETENTION", getEnv("BILLING_INVOICING_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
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

	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), ratingclient.New(ratingURL, ratingTimeout),
		publisher.NewOutboxPublisher())

	// One HTTP server: the API under /tmf-api/, the probes everywhere else.
	root := http.NewServeMux()
	api := http.NewServeMux()
	handler.NewREST(uc).Register(api)
	root.Handle("/tmf-api/", api)
	root.Handle("/", handler.Probes(sqlDB.PingContext))
	srv, err := listen(":"+port, handler.Middleware(root, logger))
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

	slog.Info("Billing Invoicing Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
