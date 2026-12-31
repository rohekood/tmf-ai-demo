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
	"tmf/pkg/erasure"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/credit-check/internal/adapter/handler"
	"tmf/services/credit-check/internal/adapter/repository"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
)

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-credit-check"
	publisherConnectionName = "tmf-credit-check-publisher"
)

// The exchange and queue of the credit check command (provisioned in
// scripts/rabbitmq/definitions.json). Callers publish cmd.credit.check.assess to the sales
// exchange with a reply-to queue; the answer goes back on that queue.
const (
	salesExchange = "ex.domain.sales"
	rpcQueue      = "q.credit.rpc"
)

// The exchange and queue of the customer events Credit Check learns customer-since dates from
// (provisioned in scripts/rabbitmq/definitions.json): Customer Management publishes
// evt.customer.created and evt.customer.updated on customer.events, which is not tmf.events.
const (
	customerEventsExchange = "customer.events"
	customerEventsQueue    = "q.credit.customer"
)

// The customer's deletion arrives on its own durable queue, so one service's failure never blocks
// another's erasure (docs/architecture/PERSONAL_DATA.md 4.3; provisioned in
// scripts/rabbitmq/definitions.json with a dead-letter exchange and queue).
const erasureQueue = "q.credit-check.customer.erasure"

// Seams for tests: the process exit and the RabbitMQ constructors, so run's error paths can be
// exercised without breaking a live broker.
var (
	exit       = os.Exit
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
	newConsumerFunc = rabbitmq.NewConsumerWithConnection
	// runRetention runs the retention job; tests replace it.
	runRetention = func(ctx context.Context, job *usecase.PurgeRestricted, interval time.Duration) {
		job.RunEvery(ctx, interval)
	}
	// listenProbes binds the probe server; tests wrap it to learn the port the kernel assigned.
	listenProbes = health.Listen
	// newPolicy builds the credit policy; tests make it fail, since ParseCurrencyLimits already
	// vets the limits run passes.
	newPolicy = domain.NewPolicy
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

	// 1. Config. DB_URL is Credit Check's own database (required): the credit history and the
	// credit exemptions, which an operator manages through the admin API (AUTH_ISSUER_URL and
	// AUTH_AUDIENCE, required: the service does not start with an unauthenticated admin API).
	// CREDIT_EXEMPT_CUSTOMER_IDS is a stand-in list of customers approved without scoring, for
	// tests and staging only (refused in production: standInExemptions). CREDIT_CURRENCY_LIMITS is a JSON object of amount thresholds per currency
	// (domain.ParseCurrencyLimits); EUR has defaults, any currency not listed is refused.
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = "amqp://guest:guest@localhost:5672/"
	}
	// The port must be an integer in 1-65535: 0 would let the kernel pick a port nothing can
	// probe. Tests that need a kernel-assigned port rewrite the address in the listenProbes seam.
	port, err := httpport.Resolve(getEnv("HTTP_PORT"), defaultHealthPort)
	if err != nil {
		return err
	}
	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return fmt.Errorf("DB_URL environment variable is required")
	}
	limits, err := domain.ParseCurrencyLimits(getEnv("CREDIT_CURRENCY_LIMITS"))
	if err != nil {
		return fmt.Errorf("invalid CREDIT_CURRENCY_LIMITS: %w", err)
	}
	standInExempt, err := standInExemptions(getEnv)
	if err != nil {
		return err
	}
	policy, err := newPolicy(standInExempt, limits)
	if err != nil {
		return err
	}
	// The credit bureau adapter is chosen with the rest of the config (CREDIT_BUREAU_PROVIDER, the
	// stand-in refused in production: bureau.go), so a bad choice stops the start before the
	// database or the broker is opened.
	bureauCfg, err := readBureauConfig(getEnv)
	if err != nil {
		return err
	}
	authn, err := apiauth.FromEnv(getEnv)
	if err != nil {
		return err
	}
	// The key of the erasure ledger and of the confirmations: the service does not start without
	// ERASURE_REF_KEY unless APP_ENV is dev, development, test or local.
	keys, err := erasure.LoadConsumerKeys(getEnv)
	if err != nil {
		return err
	}
	retention, err := readRetentionConfig(getEnv)
	if err != nil {
		return err
	}

	// 2. Database: Credit Check's own credit-history store.
	db, err := gormpool.Open(gormPostgres.Open(dbURL), getEnv)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	// Close the pool when run returns, so repeated runs in one process (tests) do not exhaust
	// the database's connection limit. DB() cannot fail for the postgres driver's *sql.DB pool.
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()
	m, err := migrate.New("file://internal/infrastructure/postgres/migrations", dbURL)
	if err != nil {
		return fmt.Errorf("failed to initialize migrations: %w", err)
	}
	defer func() { _, _ = m.Close() }()
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return fmt.Errorf("failed to run migrations: %w", err)
	}
	slog.Info("database migrations applied successfully")

	// 3. Infrastructure (RabbitMQ): the publisher carries the replies.
	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	// 4. Layers
	history := repository.NewHistoryStore(db)
	exemptions := repository.NewExemptionStore(db, keys)
	h := handler.NewCreditHandler(usecase.NewAssessCredit(policy, history, exemptions, bureauCfg.newBureau(history), bureauCfg.timeout, logger, time.Now), pub, logger)
	admin := handler.NewExemptionHandler(usecase.NewManageExemptions(exemptions, logger, time.Now), authn, logger)

	events := handler.NewCustomerEventHandler(usecase.NewRecordCustomerSince(repository.NewCustomerSinceStore(db, keys)), logger)
	// The service has no outbox, so the erasure confirmation is published directly, after the
	// commit and again on every redelivery of evt.customer.deleted.
	erasures := repository.NewErasureStore(db, keys)
	eraser := handler.NewErasureHandler(usecase.NewEraseCustomer(erasures, keys, erasure.NewConfirmationPublisher(pub), time.Now))
	retentionJob := usecase.NewPurgeRestricted(erasures, retention.months, logger)

	// 5. Listeners. It runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds it on the first
	// connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, salesExchange, rpcQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", rpcQueue, err)
		}
		if err := h.Bind(c); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s: %w", rpcQueue, err)
		}
		ec, err := newConsumerFunc(conn, customerEventsExchange, customerEventsQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", customerEventsQueue, err)
		}
		if err := events.Bind(ec); err != nil {
			_ = ec.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s: %w", customerEventsQueue, err)
		}
		xc, err := newConsumerFunc(conn, customerEventsExchange, erasureQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = ec.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", erasureQueue, err)
		}
		if err := eraser.Bind(xc); err != nil {
			_ = xc.Close()
			_ = ec.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s: %w", erasureQueue, err)
		}
		return func() { _ = xc.Close(); _ = ec.Close(); _ = c.Close() }, nil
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

	// One HTTP server: the admin API of the credit exemptions (bearer token with the admin scope)
	// under /credit-check-api/, the probes everywhere else: /healthz is liveness (no dependencies),
	// /readyz and /health report the database, the supervisor's current broker connection and
	// whether the consumers still consume.
	root := http.NewServeMux()
	root.Handle("/credit-check-api/", admin.Handler())
	root.Handle("/", health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler())
	probes, err := listenProbes(":"+port, root)
	if err != nil {
		return fmt.Errorf("failed to start health server: %w", err)
	}
	defer probes.Close()

	// The retention job of the credit-history rows kept after an erasure runs until shutdown; the
	// service waits for it to stop before it returns.
	jobCtx, stopJob := context.WithCancel(ctx)
	jobDone := make(chan struct{})
	go func() { defer close(jobDone); runRetention(jobCtx, retentionJob, retention.interval) }()
	defer func() { stopJob(); <-jobDone }()

	slog.Info("Credit Check Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
