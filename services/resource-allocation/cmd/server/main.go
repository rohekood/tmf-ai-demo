// Command server runs the Resource Allocation service: TMF652 resource orders that allocate a
// port, VLAN or ONT from a pool (and release it on cancel), the TMF634 resource catalog and the
// pool capacity, as REST and as commands from RabbitMQ, with the probes on one port and the relay
// that publishes its transactional outbox.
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

	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"

	"tmf/pkg/apiauth"
	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/envconfig"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/resource-allocation/internal/adapter/handler"
	"tmf/services/resource-allocation/internal/adapter/inventory/standin"
	"tmf/services/resource-allocation/internal/adapter/publisher"
	"tmf/services/resource-allocation/internal/adapter/repository"
	"tmf/services/resource-allocation/internal/adapter/worker"
	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/usecase"
)

const (
	// connectionName is the name the service's connection shows in the broker's management UI.
	connectionName = "tmf-resource-allocation"
	// publisherConnectionName is the name the relay's connection shows in the broker's management UI.
	publisherConnectionName = "tmf-resource-allocation-publisher"
	// resourceExchange is the topic exchange the commands arrive on and the events leave by, and
	// allocationQueue the queue bound to the two commands (scripts/rabbitmq/definitions.json).
	resourceExchange = "ex.domain.resource"
	allocationQueue  = "q.resource.allocation"
	// checkoutQueue is the queue bound to the checkout saga's cmd.inventory.resource.reserve and
	// .release on ex.domain.order (the capacity hold, docs/ARCHITECTURE.md section 10).
	checkoutQueue = "q.resource.checkout"
	// capacityQueue is the queue bound to qualification's capacity query
	// (query.inventory.resource.capacity on ex.domain.market, docs/ARCHITECTURE.md section 11).
	capacityQueue = "q.resource.capacity"
)

// Seams for tests: the process exit, the migration run, the broker dial and consumer constructor,
// and the HTTP bind, so run's failure paths can be reached without breaking a live dependency and
// the port can be kernel-assigned.
var (
	exit       = os.Exit
	migrate    = repository.Migrate
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newConsumerFunc  = rabbitmq.NewConsumerWithConnection
	listen           = health.Listen
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
)

// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test can
// observe it. outboxPruneInterval is how often it looks, a variable so a test can shorten it.
var (
	runOutboxPruner     = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	outboxPruneInterval = time.Hour
)

// defaultOutboxRetention is how long a published outbox row is kept, unless
// RESOURCE_ALLOCATION_OUTBOX_RETENTION says otherwise.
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
// DB_URL and RABBITMQ_URL (both required) with AUTH_ISSUER_URL and AUTH_AUDIENCE (pkg/apiauth),
// HTTP_PORT (default 8080), the DB_* pool settings of pkg/dbpool, and the network inventory
// adapter: RESOURCE_INVENTORY_PROVIDER (default "standin", the only one) with APP_ENV and
// RESOURCE_INVENTORY_ALLOW_STANDIN, RESOURCE_INVENTORY_TIMEOUT, and the stand-in's
// RESOURCE_STANDIN_SEED_POOLS (see readInventoryConfig).
func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return errors.New("DB_URL environment variable is required")
	}
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		return errors.New("RABBITMQ_URL environment variable is required")
	}
	// The REST API accepts only the tokens of the configured issuer and audience: without them the
	// service does not start, so it can never serve its API unauthenticated. Checked before the
	// database is opened.
	authn, err := apiauth.FromEnv(getEnv)
	if err != nil {
		return err
	}
	retention, err := envconfig.PositiveDuration("RESOURCE_ALLOCATION_OUTBOX_RETENTION", getEnv("RESOURCE_ALLOCATION_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
	}
	inv, err := readInventoryConfig(getEnv)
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

	// The only inventory adapter is the stand-in (readInventoryConfig refuses any other), over the
	// pool tables of the service's own database; it also offers the pool administration.
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	inventory := standin.New(repo)
	if inv.seedPools {
		seeded, err := inventory.Seed(ctx, tm)
		if err != nil {
			return err
		}
		if seeded {
			slog.Info("seeded the stand-in network inventory", "pools", len(standin.DefaultPools()))
		}
	}
	uc := usecase.New(repo, tm, publisher.NewOutboxPublisher(), inventory,
		usecase.WithPoolAdmin(inventory), usecase.WithInventoryTimeout(inv.timeout))
	events := handler.NewEvents(uc)
	// The checkout answers go out on the same publisher as the outbox relay's events (confirmed
	// publishes); a failed publish returns the error, so the saga command is redelivered.
	checkout := handler.NewCheckout(uc, pub)
	// The capacity query is an RPC: the answer goes to the caller's reply queue.
	capacity := handler.NewCapacity(uc, pub)

	// The consumer runs on the broker connection and dies with it: the supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, resourceExchange, allocationQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", allocationQueue, err)
		}
		for _, sub := range []struct {
			key string
			h   rabbitmq.ConsumerHandler
		}{
			{domain.CmdResourceOrderCreate, events.HandleCreate},
			{domain.CmdResourceOrderCancel, events.HandleCancel},
		} {
			if err := c.Subscribe(sub.key, sub.h); err != nil {
				_ = c.Close()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", allocationQueue, sub.key, err)
			}
		}
		hold, err := newConsumerFunc(conn, handler.OrderExchange, checkoutQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", checkoutQueue, err)
		}
		for _, sub := range []struct {
			key string
			h   rabbitmq.ConsumerHandler
		}{
			{rabbitmq.CmdInventoryResourceReserve, checkout.HandleReserve},
			{rabbitmq.CmdInventoryResourceRelease, checkout.HandleRelease},
		} {
			if err := hold.Subscribe(sub.key, sub.h); err != nil {
				_ = hold.Close()
				_ = c.Close()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", checkoutQueue, sub.key, err)
			}
		}
		query, err := newConsumerFunc(conn, handler.MarketExchange, capacityQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = hold.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", capacityQueue, err)
		}
		if err := query.Subscribe(rabbitmq.QueryInventoryResourceCapacity, capacity.HandleCapacity); err != nil {
			_ = query.Close()
			_ = hold.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", capacityQueue, rabbitmq.QueryInventoryResourceCapacity, err)
		}
		return func() { _ = query.Close(); _ = hold.Close(); _ = c.Close() }, nil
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
	// database, the broker connection and the consumer) are the only open paths; every other path,
	// the REST API under /tmf-api/ and an unknown one alike, is behind the token check (a 401
	// without a valid token, so an unknown path is not a map of the API).
	mux := http.NewServeMux()
	handler.NewREST(uc, authn).Register(mux)
	probeHandler := health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler()
	for _, p := range []string{"GET /healthz", "GET /readyz", "GET /health"} {
		mux.Handle(p, probeHandler)
	}
	srv, err := listen(":"+port, handler.Middleware(mux, logger))
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	// Run waits for the relay before returning, so no tick is left running against the pool or the
	// publisher closed by the defers above (deferred last, run first).
	outboxDone, prunerDone := make(chan struct{}), make(chan struct{})
	outboxWorker := worker.NewOutboxWorker(db, pub, resourceExchange)
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(ctx)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(ctx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()
	defer func() { <-outboxDone; <-prunerDone }()

	slog.Info("Resource Allocation Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
