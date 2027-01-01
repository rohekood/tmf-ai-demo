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
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/adapter/handler"
	"tmf/services/account-payment/internal/adapter/repository"
	"tmf/services/account-payment/internal/adapter/worker"
	"tmf/services/account-payment/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
)

// connectionName is the name the broker UI lists the service's connection under.
const connectionName = "tmf-account-payment"

// The exchange the service consumes Customer Management's customer events from (the one its outbox
// relay publishes to, which is not tmf.events), and the queue bound to it (provisioned in scripts/rabbitmq/definitions.json).
const (
	customerEventsExchange = "customer.events"
	customerEventsQueue    = "q.account.payment"
)

// The erasure of a customer (evt.customer.deleted, docs/architecture/PERSONAL_DATA.md 4.3) is consumed
// from ACCOUNT_PAYMENT_ERASURE_QUEUE. Unset, that is customerEventsQueue: the queue scripts/rabbitmq/
// definitions.json already binds to evt.customer.deleted, so the service starts on today's topology.
// The contract wants a queue of its own, so one failing consumer never blocks another's erasure:
// set the variable to q.account-payment.customer.erasure once definitions.json declares it (with its dead-letter
// exchange, DLQ and binding to customer.events for evt.customer.deleted); the service then listens on
// it for evt.customer.deleted and customerEventsQueue no longer handles that key.
const erasureQueueEnv = "ACCOUNT_PAYMENT_ERASURE_QUEUE"

// The retention of the anonymised payments and billing accounts (PERSONAL_DATA.md 4.7: payment
// records are kept 7 years, decided by the owner 2026-12-28). The period can be made longer, never
// shorter than the legal one.
const (
	retentionMonthsEnv     = "ACCOUNT_PAYMENT_RETENTION_MONTHS"
	defaultRetentionMonths = 84
	financialYearEndEnv    = "ACCOUNT_PAYMENT_FINANCIAL_YEAR_END"
	financialYearZoneEnv   = "ACCOUNT_PAYMENT_FINANCIAL_YEAR_TIMEZONE"
	retentionIntervalEnv   = "ACCOUNT_PAYMENT_RETENTION_INTERVAL"
	defaultRetentionEvery  = 24 * time.Hour
)

// The saga's payment commands arrive on the order saga's exchange, on a queue of their own
// (provisioned in scripts/rabbitmq/definitions.json, with its dead-letter chain): the replies go
// back to the same exchange. SAGA_PAYMENT_CONSUMER=false turns the saga's payment step off (the
// service then only keeps billing accounts and the REST API), for a deployment that still runs
// mock-billing on those commands.
const (
	sagaPaymentQueue    = "q.account.payment.saga"
	sagaPaymentEnvFlag  = "SAGA_PAYMENT_CONSUMER"
	publisherConnection = connectionName + "-publisher"
)

// messageTimeout is how long a consumer gives one message, the budget the database work and a
// gateway call share.
const messageTimeout = 30 * time.Second

// Seams for tests: the process exit, the RabbitMQ constructors (so run's error paths can be
// exercised without breaking a live broker), and the HTTP server's bind, which tests wrap to learn
// the port the kernel assigned to a test port, instead of probing for a free port and racing other
// processes for it.
var (
	exit       = os.Exit
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newConsumerFunc  = rabbitmq.NewConsumerWithConnection
	listenProbes     = health.Listen
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnection)
	}
)

// defaultOutboxRetention is how long a published outbox row is kept, unless
// ACCOUNT_PAYMENT_OUTBOX_RETENTION says otherwise.
const defaultOutboxRetention = 7 * 24 * time.Hour

// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test can
// observe it. outboxPruneInterval is how often it looks, a variable so a test can shorten it.
var (
	runOutboxPruner     = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	outboxPruneInterval = time.Hour
)

// runRetention runs the retention job until ctx ends; a seam so a test can observe it.
var runRetention = func(ctx context.Context, job *usecase.PurgeErased, every time.Duration) { job.RunEvery(ctx, every) }

// defaultHealthPort is the HTTP server's port unless HTTP_PORT says otherwise; a variable so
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

	// 1. Config. The payment gateway adapter is chosen first (GATEWAY_PROVIDER, refused as the mock
	// in production: gateway.go), so a bad choice stops the start before the database or the
	// broker is opened.
	gw, err := newGateway(getEnv)
	if err != nil {
		return err
	}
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

	// The operator's refund route accepts only the tokens of the configured issuer and audience:
	// without them the service does not start, so the money-moving route is never open.
	authn, err := apiauth.FromEnv(getEnv)
	if err != nil {
		return err
	}

	retention, err := envconfig.PositiveDuration("ACCOUNT_PAYMENT_OUTBOX_RETENTION", getEnv("ACCOUNT_PAYMENT_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
	}

	// The key of the erasure ledger and of the confirmations: the service does not start without
	// ERASURE_REF_KEY unless APP_ENV is dev, development, test or local.
	erasureKeys, err := erasure.LoadConsumerKeys(getEnv)
	if err != nil {
		return err
	}
	erasureQueue := customerEventsQueue
	if q := getEnv(erasureQueueEnv); q != "" {
		erasureQueue = q
	}
	retentionMonths, err := envconfig.IntAtLeast(retentionMonthsEnv, getEnv(retentionMonthsEnv), defaultRetentionMonths, defaultRetentionMonths)
	if err != nil {
		return err
	}
	yearEnd, err := repository.ParseFinancialYearEnd(getEnv(financialYearEndEnv))
	if err != nil {
		return fmt.Errorf("%s: %w", financialYearEndEnv, err)
	}
	if yearEnd.Zone, err = repository.ParseFinancialYearZone(getEnv(financialYearZoneEnv)); err != nil {
		return fmt.Errorf("%s: %w", financialYearZoneEnv, err)
	}
	slog.Info("payment retention clock", "financialYearEnd", yearEnd.String(), "financialYearTimezone", yearEnd.Zone, "retentionMonths", retentionMonths,
		"rule", "payments of erased accounts are deleted retentionMonths after the end of the financial year of the payment date")
	retentionEvery, err := envconfig.PositiveDuration(retentionIntervalEnv, getEnv(retentionIntervalEnv), defaultRetentionEvery, "24h")
	if err != nil {
		return err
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

	// 4. Layers. The payment gateway is the adapter newGateway chose.
	gwTimeout, err := gatewayTimeout(getEnv)
	if err != nil {
		return err
	}
	uc := usecase.New(repository.NewRepository(db, repository.WithErasureKeys(erasureKeys)), gw, usecase.WithGatewayTimeout(gwTimeout))
	events := handler.NewEventHandler(uc)
	eraser := repository.NewEraser(db, erasureKeys, retention, yearEnd)
	erasures := handler.NewErasureHandler(eraser)

	// The publisher relays the outbox (the operator's evt.payment.refunded) and, with the saga's
	// payment step on, answers its commands: it is needed either way.
	publisher, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = publisher.Close() }()
	if err := publisher.DeclareTopicExchange(handler.SagaExchange, true, false, false, false); err != nil {
		return fmt.Errorf("failed to declare exchange %s: %w", handler.SagaExchange, err)
	}
	sagaPayments := getEnv(sagaPaymentEnvFlag) != "false"
	sagaHandler := handler.NewSagaHandler(uc, publisher)

	// 5. Listeners. It runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, customerEventsExchange, customerEventsQueue, rabbitmq.WithMessageTimeout(messageTimeout))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", customerEventsQueue, err)
		}
		for _, s := range []struct {
			key    string
			handle rabbitmq.ConsumerHandler
		}{
			{handler.CustomerCreatedEvent, events.HandleCustomerCreated},
			{handler.CustomerUpdatedEvent, events.HandleCustomerChanged},
			{handler.CustomerStateChangeEvent, events.HandleCustomerChanged},
		} {
			if err := c.Subscribe(s.key, s.handle); err != nil {
				_ = c.Close()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", customerEventsQueue, s.key, err)
			}
		}
		stop := func() { _ = c.Close() }
		if erasureQueue == customerEventsQueue {
			if err := erasures.Bind(c); err != nil {
				stop()
				return nil, fmt.Errorf("failed to subscribe %s: %w", customerEventsQueue, err)
			}
		} else {
			ec, err := newConsumerFunc(conn, customerEventsExchange, erasureQueue, rabbitmq.WithMessageTimeout(messageTimeout))
			if err != nil {
				stop()
				return nil, fmt.Errorf("failed to create consumer %s: %w", erasureQueue, err)
			}
			stop = func() { _ = c.Close(); _ = ec.Close() }
			if err := erasures.Bind(ec); err != nil {
				stop()
				return nil, fmt.Errorf("failed to subscribe %s: %w", erasureQueue, err)
			}
		}
		if !sagaPayments {
			return stop, nil
		}
		sc, err := newConsumerFunc(conn, handler.SagaExchange, sagaPaymentQueue, rabbitmq.WithMessageTimeout(messageTimeout))
		if err != nil {
			stop()
			return nil, fmt.Errorf("failed to create consumer %s: %w", sagaPaymentQueue, err)
		}
		stopErasure := stop
		stop = func() { stopErasure(); _ = sc.Close() }
		for key, handle := range map[string]rabbitmq.ConsumerHandler{
			handler.AuthorizeCommand:    sagaHandler.HandleAuthorize,
			handler.VoidCommand:         sagaHandler.HandleVoid,
			handler.OrderCancelledEvent: sagaHandler.HandleOrderCancelled,
		} {
			if err := sc.Subscribe(key, handle); err != nil {
				stop()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", sagaPaymentQueue, key, err)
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

	// One HTTP server: the TMF666 and TMF676 APIs under /tmf-api/ (open, but for the operator's refund
	// route, which needs a token with payment:refund:any, the bill collection and the consent routes, which
	// need their own scopes), the probes everywhere else
	// (/healthz is liveness, /readyz and /health report the database and the supervisor's current
	// broker connection).
	root := http.NewServeMux()
	root.Handle("/tmf-api/", handler.NewRestHandler(uc, handler.WithOperatorRefund(authn), handler.WithBillCollection(authn), handler.WithRecurringConsent(authn)).Handler())
	root.Handle("/", health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler())
	server, err := listenProbes(":"+port, root)
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer server.Close()

	// The relay publishes the transactional outbox (evt.payment.refunded of the operator's refund)
	// and the pruner deletes what it published long ago. Run waits for both before returning, so no
	// tick runs against the pool or the publisher closed by the defers above.
	outboxDone, prunerDone := make(chan struct{}), make(chan struct{})
	outboxWorker := worker.NewOutboxWorker(db, publisher, handler.SagaExchange)
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(ctx)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(ctx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()
	defer func() { <-outboxDone; <-prunerDone }()

	// The retention job deletes the anonymised payments and accounts after the legal period.
	jobCtx, stopJob := context.WithCancel(ctx)
	jobDone := make(chan struct{})
	retentionJob := usecase.NewPurgeErased(eraser, retentionMonths, logger)
	go func() { defer close(jobDone); runRetention(jobCtx, retentionJob, retentionEvery) }()
	defer func() { stopJob(); <-jobDone }()

	slog.Info("Account Payment Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
