package app

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"time"

	"tmf/pkg/dbpool"
	"tmf/pkg/erasure"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/adapter/handler"
	"tmf/services/pocv/internal/adapter/repository"
	"tmf/services/pocv/internal/adapter/rpc"
	"tmf/services/pocv/internal/adapter/worker"
	pgmigrations "tmf/services/pocv/internal/infrastructure/postgres"
	"tmf/services/pocv/internal/usecase"

	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-pocv"
	publisherConnectionName = "tmf-pocv-publisher"
	rpcConnectionName       = "tmf-pocv-cart-rpc"
)

// The saga consumer's topology. DefaultConfig and Run use these, and the saga integration tests
// build their consumer from them. The drift test (TestSagaTopology_MatchesDefinitionsJSON) is what
// ties them to scripts/rabbitmq/definitions.json: a change here that the file does not match fails
// it. Only the exchange, queue and binding key are covered; the DLX/DLQ names come from pkg/rabbitmq.
const (
	SagaExchange   = "ex.domain.order"
	SagaQueue      = "q.pocv.saga"
	SagaBindingKey = "#"

	// The quote handover consumer: evt.quote.accepted from the quote service starts a saga.
	QuoteExchange   = "ex.domain.sales"
	QuoteQueue      = "q.pocv.quote.accepted"
	QuoteBindingKey = rabbitmq.EvtQuoteAccepted

	// The handover asks Credit Check and fails closed without an answer, so an outage is retried
	// for about two minutes (2+4+8+16+32+64 s) before the event is dead-lettered for an operator
	// to replay, instead of the consumer's default of about 3.5 s.
	QuoteMaxRetries   = 6
	QuoteRetryBackoff = 2 * time.Second

	// The erasure consumer (docs/architecture/PERSONAL_DATA.md s.4.3): evt.customer.deleted from
	// Customer Management, on a queue of its own so no other service's failure blocks this erase.
	ErasureExchange   = "customer.events"
	ErasureQueue      = "q.pocv.customer.erasure"
	ErasureBindingKey = "evt.customer.deleted"
)

// Constructors of the RabbitMQ components that can fail after the publisher is
// up; variables so tests can drive those error paths.
var (
	newRPCClient = rabbitmq.NewRPCClient
	newConsumer  = rabbitmq.NewConsumerWithConnection
	applyPool    = dbpool.Apply
	runOutbox    = func(ctx context.Context, w *worker.OutboxWorker) { w.Start(ctx) }
	// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test
	// can observe it. outboxPruneInterval is how often it looks, a variable so a test can shorten it.
	runOutboxPruner     = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	outboxPruneInterval = time.Hour
	// loadErasureKeys reads ERASURE_REF_KEY: the service does not start without it unless APP_ENV is
	// dev, development, test or local (pkg/erasure).
	loadErasureKeys = func() (*erasure.Keys, error) { return erasure.LoadConsumerKeys(os.Getenv) }
	dialRabbit      = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumers' connection.
	rabbitRetryDelay = 2 * time.Second
	// listenProbes binds the probe server; tests wrap it to rewrite the porttest Sentinel to port 0
	// and learn the port the kernel assigned (an empty HealthPort is also kernel-assigned), instead
	// of probing for a free port and racing other processes for it.
	listenProbes = health.Listen
)

// DefaultOutboxRetention is how long a published outbox row is kept (for diagnosis and replay)
// before the pruner deletes it.
const DefaultOutboxRetention = 7 * 24 * time.Hour

// Config holds all connection configuration for the application.
type Config struct {
	DatabaseURL string // postgres:// URL (golang-migrate needs the URL form)
	RabbitMQURL string
	Exchange    string
	QueueName   string
	// HealthPort is the port of the probe server (/healthz, /readyz, /health). Run rejects a
	// non-empty value that is not an integer from 1 to 65535 (pkg/httpport), so a second entry
	// point cannot bypass the check cmd/server makes. Empty is left to the kernel, which picks
	// a free port (the zero Config in tests); the services' configuration never produces it,
	// because an empty HTTP_PORT resolves to the default 8080 before Run is called.
	HealthPort string
	// SagaTimeout is how long a saga may wait for a provider reply before the
	// TimeoutMonitor times it out; TimeoutInterval is how often it looks.
	SagaTimeout     time.Duration
	TimeoutInterval time.Duration
	// CompensationMaxAttempts is how many times the monitor re-sends the inventory
	// release of a COMPENSATING saga before it marks the saga FAILED.
	CompensationMaxAttempts int
	// ReviewSLA is the review SLA of held credit-referral orders the monitor enforces (a reminder,
	// then an automatic rejection). The zero value enforces nothing.
	ReviewSLA usecase.ReviewSLA
	// OutboxRetention is how long a PUBLISHED outbox row is kept before the pruner deletes it.
	// Zero or negative means DefaultOutboxRetention, never "delete at once": cmd/server rejects a
	// non-positive POCV_OUTBOX_RETENTION, and the zero Config of a test must not wipe the table.
	OutboxRetention time.Duration
	// DBPool bounds the database connection pool (pkg/dbpool). The zero value means the
	// dbpool defaults, never an unbounded pool.
	DBPool dbpool.Config
	// ErasureKeys are the keys of the tombstone ledger and the confirmation. Nil means Run loads them
	// from the environment (ERASURE_REF_KEY) and refuses to start without the key.
	ErasureKeys *erasure.Keys
}

// DefaultConfig returns a Config with default local values.
func DefaultConfig() Config {
	return Config{
		DatabaseURL: "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable",
		RabbitMQURL: "amqp://guest:guest@localhost:5672/",
		Exchange:    SagaExchange,
		QueueName:   SagaQueue,
		HealthPort:  "8080",

		SagaTimeout:     usecase.DefaultSagaTimeout,
		TimeoutInterval: usecase.DefaultTimeoutInterval,

		CompensationMaxAttempts: usecase.DefaultCompensationMaxAttempts,

		ReviewSLA: usecase.DefaultReviewSLA(),

		OutboxRetention: DefaultOutboxRetention,

		DBPool: dbpool.DefaultConfig(),
	}
}

// openDB opens the database and bounds its pool. The zero pool means the dbpool defaults; any
// other value is sanitized by dbpool.Apply (minimum of 2, idle at most open), the same rules as
// the environment. It fails, rather than running with an unbounded pool, if gorm has no
// *sql.DB underneath.
func openDB(dialector gorm.Dialector, pool dbpool.Config) (*gorm.DB, *sql.DB, error) {
	db, err := gorm.Open(dialector, &gorm.Config{})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to connect to database: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to bound database pool: %w", err)
	}
	if pool == (dbpool.Config{}) {
		pool = dbpool.DefaultConfig()
	}
	applyPool(sqlDB, pool)
	return db, sqlDB, nil
}

// Run wires up all application components and runs until ctx is cancelled.
// Returns an error if any component fails to initialize.
func Run(ctx context.Context, cfg Config) error {
	if cfg.HealthPort != "" {
		if err := httpport.Validate(cfg.HealthPort); err != nil {
			return err
		}
	}
	erasureKeys := cfg.ErasureKeys
	if erasureKeys == nil {
		var err error
		if erasureKeys, err = loadErasureKeys(); err != nil {
			return err
		}
	}
	db, sqlDB, err := openDB(gormPostgres.Open(cfg.DatabaseURL), cfg.DBPool)
	if err != nil {
		return err
	}
	// Close the pool when run returns, so repeated runs in one process (tests) do not exhaust
	// the database's connection limit.
	defer func() { _ = sqlDB.Close() }()

	// Database schema: SQL migrations (golang-migrate), never gorm AutoMigrate.
	if err := pgmigrations.Migrate(cfg.DatabaseURL); err != nil {
		return fmt.Errorf("failed to run migrations: %w", err)
	}

	// RabbitMQ Publisher
	rmqPub, err := rabbitmq.NewNamedPublisher(cfg.RabbitMQURL, publisherConnectionName)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = rmqPub.Close() }()

	// RPC Client
	rpcClient, err := newRPCClient(cfg.RabbitMQURL, rabbitmq.WithConnectionName(rpcConnectionName), rabbitmq.WithExchange("ex.domain.commerce"), rabbitmq.WithReplyQueue(rabbitmq.DirectReplyToQueue))
	if err != nil {
		return fmt.Errorf("failed to create RPC client: %w", err)
	}
	defer func() { _ = rpcClient.Close() }()

	// Application layers
	repo := repository.NewSagaRepository(db, repository.WithErasureKeys(erasureKeys))
	cartClient := rpc.NewCartClient(rpcClient)
	tm := repository.NewTransactionManager(db)
	uc := usecase.NewSagaUseCase(repo, tm, cartClient, usecase.WithCreditClient(rpc.NewCreditClient(rpcClient)))
	h := handler.NewRabbitMQHandler(uc, rmqPub)
	rpcHandler := handler.NewRPCHandler(uc, rmqPub, slog.Default())

	// Outbox Worker
	outboxWorker := worker.NewOutboxWorker(db, rmqPub, cfg.Exchange)
	retention := cfg.OutboxRetention
	if retention <= 0 {
		retention = DefaultOutboxRetention
	}
	eraser := repository.NewEraser(db, erasureKeys, retention)
	// The workers stop only on their context. workCtx is cancelled by the single defer below
	// before it waits for them, so an early return (a failed broker dial or Supervise) ends
	// them instead of blocking on a ctx the caller never cancels.
	workCtx, cancelWork := context.WithCancel(ctx)
	outboxDone := make(chan struct{})
	go func() {
		defer close(outboxDone)
		runOutbox(workCtx, outboxWorker)
	}()

	// Outbox pruner: the relay never deletes what it published, so this removes the PUBLISHED
	// rows older than the retention; it stops with workCtx.
	prunerDone := make(chan struct{})
	go func() {
		defer close(prunerDone)
		runOutboxPruner(workCtx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()

	// Saga timeout monitor: stops with workCtx.
	monitorOpts := []usecase.TimeoutOption{usecase.WithCompensationMaxAttempts(cfg.CompensationMaxAttempts)}
	if cfg.ReviewSLA.Enabled() {
		monitorOpts = append(monitorOpts, usecase.WithReviewSLA(cfg.ReviewSLA))
	}
	monitor := usecase.NewTimeoutMonitor(repo, tm, cfg.SagaTimeout, cfg.TimeoutInterval, time.Now, monitorOpts...)
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		monitor.Run(workCtx)
	}()
	// Run cancels and waits for all three before returning (deferred after the pool and
	// publisher closes, so it runs first), so no tick is left running against a closed
	// publisher or database.
	defer func() {
		cancelWork()
		<-outboxDone
		<-prunerDone
		<-monitorDone
	}()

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

		// The saga consumer's queue is cfg.QueueName ("q.pocv.saga" by default).
		consumer, err := newConsumer(conn, cfg.Exchange, cfg.QueueName, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer: %w", err)
		}
		consumers = append(consumers, consumer)

		if err := consumer.Subscribe(SagaBindingKey, h.HandleSagaEvent); err != nil {
			stop()
			return nil, fmt.Errorf("failed to subscribe: %w", err)
		}

		rpcConsumer, err := newConsumer(conn, cfg.Exchange, "q.pocv.rpc", rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			stop()
			return nil, fmt.Errorf("failed to create rpc consumer: %w", err)
		}
		consumers = append(consumers, rpcConsumer)

		if err := rpcHandler.BindRPCHandlers(rpcConsumer); err != nil {
			stop()
			return nil, fmt.Errorf("failed to bind rpc handlers: %w", err)
		}

		quoteConsumer, err := newConsumer(conn, QuoteExchange, QuoteQueue, rabbitmq.WithMessageTimeout(30*time.Second),
			rabbitmq.WithMaxRetries(QuoteMaxRetries), rabbitmq.WithRetryBackoff(QuoteRetryBackoff))
		if err != nil {
			stop()
			return nil, fmt.Errorf("failed to create quote consumer: %w", err)
		}
		consumers = append(consumers, quoteConsumer)

		if err := quoteConsumer.Subscribe(QuoteBindingKey, h.HandleQuoteAccepted); err != nil {
			stop()
			return nil, fmt.Errorf("failed to subscribe to quotes: %w", err)
		}

		// evt.customer.deleted: erase the customer's sagas, audit rows and outbox rows in one
		// transaction. A malformed body is dead-lettered without retries, a database failure is retried.
		erasureConsumer, err := newConsumer(conn, ErasureExchange, ErasureQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			stop()
			return nil, fmt.Errorf("failed to create erasure consumer: %w", err)
		}
		consumers = append(consumers, erasureConsumer)

		if err := erasureConsumer.Subscribe(ErasureBindingKey, erasure.Handler(eraser.EraseCustomer)); err != nil {
			stop()
			return nil, fmt.Errorf("failed to subscribe to customer erasure: %w", err)
		}
		return stop, nil
	}
	conn, err := dialRabbit(cfg.RabbitMQURL)
	if err != nil {
		return fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}
	sup, err := rabbitmq.Supervise(conn, func() (*amqp.Connection, error) { return dialRabbit(cfg.RabbitMQURL) }, setup,
		rabbitmq.WithSuperviseRetryDelay(rabbitRetryDelay))
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() { _ = sup.Close() }()

	// Probe server: /healthz is liveness (no dependencies), /readyz and /health report the
	// database and the supervisor's current broker connection.
	probes, err := listenProbes(":"+cfg.HealthPort, health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler())
	if err != nil {
		return fmt.Errorf("failed to start health server: %w", err)
	}
	defer probes.Close()

	slog.Info("POCV Service Started")
	<-ctx.Done()
	slog.Info("POCV Service stopped")
	return nil
}
