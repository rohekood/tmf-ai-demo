package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/dbpool"
	"tmf/pkg/envconfig"
	"tmf/pkg/erasure"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/qualification/internal/adapter/cache"
	"tmf/services/qualification/internal/adapter/handler"
	"tmf/services/qualification/internal/adapter/rpc"
	"tmf/services/qualification/internal/infrastructure/postgres"
	"tmf/services/qualification/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	_ "github.com/lib/pq"
)

// rpcClient is what run needs from an RPC client: requests and Close.
type rpcClient interface {
	rpc.Requester
	rpc.RPCCaller
	Close() error
}

// categoryCacheTTL bounds how long a category name to id mapping is reused.
const categoryCacheTTL = 30 * time.Second

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName           = "tmf-qualification"
	publisherConnectionName  = "tmf-qualification-publisher"
	gisRPCConnectionName     = "tmf-qualification-gis-rpc"
	catalogRPCConnectionName = "tmf-qualification-catalog-rpc"
)

// The GDPR erasure consumer (docs/architecture/PERSONAL_DATA.md s.4.3): evt.customer.deleted on the
// exchange customer.events, on the service's own durable queue (a queue per service, so one
// service's failure never blocks another's erasure) named by QUALIFICATION_ERASURE_QUEUE, normally
// q.qualification.customer.erasure, with its dead-letter exchange and DLQ in
// scripts/rabbitmq/definitions.json. It is off while the variable is unset: the chart and compose
// must provision ERASURE_REF_KEY and the queue first (services/qualification/docs/ARCHITECTURE.md,
// "GDPR erasure"), because the broker declares queues passively and a queue missing there would
// stop the consumers.
const (
	erasureQueueEnv    = "QUALIFICATION_ERASURE_QUEUE"
	erasureExchange    = "customer.events"
	evtCustomerDeleted = "evt.customer.deleted"
)

// Seams for tests: the process exit and the infrastructure constructors.
var (
	osExit     = os.Exit
	sqlOpen    = sql.Open
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumers' connection.
	rabbitRetryDelay = 2 * time.Second
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
	newConsumerFunc = rabbitmq.NewConsumerWithConnection
	// listenProbes binds the probe server; tests wrap it to learn the port the kernel assigned to
	// their sentinel port, instead of probing for a free port and racing other processes for it.
	listenProbes = health.Listen
	// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test
	// can observe it. outboxPruneInterval is how often it looks, a variable so a test can
	// shorten it.
	runOutboxPruner     = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	outboxPruneInterval = time.Hour
	// runSessionPruner runs the session retention job until ctx ends; a seam so a test can
	// observe it.
	runSessionPruner = func(ctx context.Context, job *usecase.PruneSessions, interval time.Duration) {
		job.RunEvery(ctx, interval)
	}
	newRPCClient = func(url string, opts ...rabbitmq.RPCClientOption) (rpcClient, error) {
		c, err := rabbitmq.NewRPCClient(url, opts...)
		if err != nil {
			return nil, err
		}
		return c, nil
	}
)

// defaultOutboxRetention is how long a published outbox row is kept (for diagnosis and replay)
// unless QUALIFICATION_OUTBOX_RETENTION says otherwise.
const defaultOutboxRetention = 7 * 24 * time.Hour

// The retention of the qualification sessions (services/qualification/docs/ARCHITECTURE.md,
// "Retention of the sessions"): a session is refused once expires_at has passed and deleted
// QUALIFICATION_SESSION_GRACE later (a Go duration, default 24h, must be positive: a
// recommendation, not a decided business value, so configuration); the job runs at start and every
// QUALIFICATION_SESSION_PRUNE_INTERVAL (default 1h, must be positive).
const (
	defaultSessionGrace = 24 * time.Hour
	defaultPruneEvery   = time.Hour
)

// defaultHealthPort is the probe server's port unless HTTP_PORT says otherwise.
const defaultHealthPort = "8080"

// portOf returns the probe server's port: HTTP_PORT, or the default when unset or empty. It must
// be an integer in 1-65535: 0 would let the kernel pick a port nothing can probe, and a
// non-numeric value only fails at bind time. Tests that need a kernel-assigned port rewrite the
// address in the listenProbes seam; the configuration never admits 0.
func portOf(getEnv func(string) string) (string, error) {
	return httpport.Resolve(getEnv("HTTP_PORT"), defaultHealthPort)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Getenv); err != nil {
		slog.Error("Fatal error", "error", err)
		osExit(1)
	}
}

func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)
	logger.Info("Starting Qualification Service...")

	port, err := portOf(getEnv)
	if err != nil {
		return err
	}

	retention, err := envconfig.PositiveDuration("QUALIFICATION_OUTBOX_RETENTION", getEnv("QUALIFICATION_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
	}

	sessionGrace, err := envconfig.PositiveDuration("QUALIFICATION_SESSION_GRACE", getEnv("QUALIFICATION_SESSION_GRACE"), defaultSessionGrace, "24h")
	if err != nil {
		return err
	}
	sessionPruneInterval, err := envconfig.PositiveDuration("QUALIFICATION_SESSION_PRUNE_INTERVAL", getEnv("QUALIFICATION_SESSION_PRUNE_INTERVAL"), defaultPruneEvery, "1h")
	if err != nil {
		return err
	}

	// With the erasure consumer on, the erasure keys are required: without ERASURE_REF_KEY the
	// service does not start, unless APP_ENV is one of dev, development, test or local (then the
	// public development key is used and a warning logged).
	erasureQueue := getEnv(erasureQueueEnv)
	var erasureKeys *erasure.Keys
	var dbOpts []postgres.Option
	if erasureQueue != "" {
		if erasureKeys, err = erasure.LoadConsumerKeys(getEnv); err != nil {
			return err
		}
		dbOpts = append(dbOpts, postgres.WithErasureKeys(erasureKeys))
	} else {
		logger.Warn(erasureQueueEnv + " is not set: evt.customer.deleted is not consumed, a deleted customer's qualification sessions are not erased")
	}

	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = "amqp://guest:guest@localhost:5672/"
	}

	dbURL := getEnv("POSTGRES_URL")
	if dbURL == "" {
		dbURL = "postgres://postgres:password@localhost:5432/tmf_qualification_db?sslmode=disable"
	}

	rmqPub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create Publisher: %w", err)
	}
	defer func() { _ = rmqPub.Close() }()

	if err := runMigrations(dbURL, logger); err != nil {
		return err
	}

	db, err := sqlOpen("postgres", dbURL)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	defer func() { _ = db.Close() }()
	if err := dbpool.Configure(db, getEnv); err != nil {
		return err
	}

	if err := db.Ping(); err != nil {
		return fmt.Errorf("failed to ping database: %w", err)
	}
	logger.Info("Connected to PostgreSQL")

	sessionRepo := postgres.NewSessionRepository(db, dbOpts...)
	txManager := postgres.NewTxManager(db, dbOpts...)

	// evt.qual.checked is written to outbox_events in the same transaction as
	// the session and relayed to RabbitMQ by this worker.
	outboxWorker := postgres.NewOutboxWorker(db, rmqPub, "ex.domain.market", logger)
	workerCtx, workerCancel := context.WithCancel(ctx)
	workerDone, prunerDone, sessionsDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer func() {
		workerCancel()
		<-workerDone
		<-prunerDone
		<-sessionsDone
	}()
	go func() {
		defer close(workerDone)
		outboxWorker.Start(workerCtx)
	}()
	// The relay never deletes what it published: the pruner removes the PUBLISHED rows older than
	// the retention.
	go func() {
		defer close(prunerDone)
		runOutboxPruner(workerCtx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()

	// The session retention job: deletes the sessions that expired longer ago than the grace
	// period, at start and then every interval; shutdown waits for it.
	go func() {
		defer close(sessionsDone)
		runSessionPruner(workerCtx, usecase.NewPruneSessions(postgres.NewSessionPruner(txManager, sessionGrace, postgres.DefaultPruneBatch), logger), sessionPruneInterval)
	}()

	redisAddr := getEnv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}
	redisUser := getEnv("REDIS_USER")
	redisPassword := getEnv("REDIS_PASSWORD")

	redisClient, err := cache.NewRedisClient(redisAddr, redisUser, redisPassword)
	if err != nil {
		logger.Warn("Redis not available, continuing without cache", "error", err)
	} else {
		defer func() { _ = redisClient.Close() }()
		logger.Info("Connected to Redis", "addr", redisAddr)
	}

	gisRPCClient, err := newRPCClient(rabbitURL, rabbitmq.WithConnectionName(gisRPCConnectionName), rabbitmq.WithExchange("ex.domain.market"), rabbitmq.WithReplyQueue(rabbitmq.DirectReplyToQueue), rabbitmq.WithLogger(logger))
	if err != nil {
		return fmt.Errorf("failed to create RPC client: %w", err)
	}
	defer func() { _ = gisRPCClient.Close() }()

	gisClient := rpc.NewGISClient(gisRPCClient)
	if redisClient != nil {
		gisClient = rpc.NewCachedGISClient(gisClient, redisClient.Client, logger, "qualification:")
	}

	invClient := rpc.NewInventoryClient(gisRPCClient)

	catalogPricingRPCClient, err := newRPCClient(rabbitURL, rabbitmq.WithConnectionName(catalogRPCConnectionName), rabbitmq.WithExchange("catalog_events"), rabbitmq.WithReplyQueue(rabbitmq.DirectReplyToQueue), rabbitmq.WithLogger(logger))
	if err != nil {
		return fmt.Errorf("failed to create catalog pricing RPC client: %w", err)
	}
	defer func() { _ = catalogPricingRPCClient.Close() }()

	// Qualification passes category names (default "Fiber"); offerings reference category ids.
	catClient := rpc.NewCategoryResolvingCatalogClient(rpc.NewCatalogRPCClient(catalogPricingRPCClient), catalogPricingRPCClient, categoryCacheTTL, time.Now)

	catalogPricingClient := rpc.NewCatalogPricingClient(catalogPricingRPCClient)

	checkUC := usecase.NewCheckEligibility(
		gisClient,
		invClient,
		catClient,
		sessionRepo,
		postgres.NewOutboxRepository(db),
		txManager,
		catalogPricingClient,
		logger,
	)

	h := handler.NewRabbitMQHandler(checkUC, logger)
	rpcHandler := handler.NewRPCHandler(sessionRepo, rmqPub, logger)

	// The consumers run on the broker connection and die with it: the shared consumer's delivery
	// loop ends silently and never resubscribes. The supervisor builds them on the first
	// connection and rebuilds them on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		var consumers []rabbitmq.Consumer
		stop := func() {
			for _, c := range consumers {
				_ = c.Close()
			}
		}

		commandConsumer, err := newConsumerFunc(conn, "ex.domain.market", "q.qual.command", rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create command Consumer: %w", err)
		}
		consumers = append(consumers, commandConsumer)

		if err := commandConsumer.Subscribe(rabbitmq.CmdQualEligibilityCheck, h.HandleCheckCommand); err != nil {
			stop()
			return nil, fmt.Errorf("failed to subscribe command: %w", err)
		}

		rpcConsumer, err := newConsumerFunc(conn, "ex.domain.market", "q.qual.rpc", rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			stop()
			return nil, fmt.Errorf("failed to create RPC Consumer: %w", err)
		}
		consumers = append(consumers, rpcConsumer)

		if err := rpcHandler.BindRPCHandlers(rpcConsumer); err != nil {
			stop()
			return nil, fmt.Errorf("failed to bind RPC handlers: %w", err)
		}

		if erasureKeys != nil {
			// evt.customer.deleted: erase the customer's sessions, audit rows and outbox rows in one
			// transaction. A malformed body is dead-lettered without retries, a database failure is
			// retried.
			eraser := postgres.NewEraser(db, erasureKeys, retention)
			erasureConsumer, err := newConsumerFunc(conn, erasureExchange, erasureQueue, rabbitmq.WithMessageTimeout(30*time.Second))
			if err != nil {
				stop()
				return nil, fmt.Errorf("failed to create erasure Consumer: %w", err)
			}
			consumers = append(consumers, erasureConsumer)
			if err := erasureConsumer.Subscribe(evtCustomerDeleted, erasure.Handler(eraser.EraseCustomer)); err != nil {
				stop()
				return nil, fmt.Errorf("failed to subscribe erasure: %w", err)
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

	// Probe server: /healthz is liveness (no dependencies), /readyz and /health report the
	// database and the supervisor's current broker connection.
	probes, err := listenProbes(":"+port, health.New(db.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler())
	if err != nil {
		return fmt.Errorf("failed to start health server: %w", err)
	}
	defer probes.Close()

	logger.Info("Qualification Service Ready. Waiting for commands...")

	<-ctx.Done()
	logger.Info("Shutting down...")
	return nil
}

func runMigrations(dbURL string, logger *slog.Logger) error {
	m, err := migrate.New(
		"file://internal/infrastructure/postgres/migrations",
		dbURL,
	)
	if err != nil {
		return fmt.Errorf("failed to create migration instance: %w", err)
	}

	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return fmt.Errorf("failed to run migrations: %w", err)
	}
	logger.Info("Migrations completed successfully.")
	return nil
}
