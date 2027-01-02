// Command server runs the Appointment and Work Force Management service: the TMF646 time slot
// search and appointment API and the TMF697 work order API over PostgreSQL, with the probe
// endpoints on the same port, and the relay that publishes its transactional outbox to RabbitMQ.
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
	"tmf/pkg/erasure"
	"tmf/pkg/httpport"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/adapter/consumer"
	"tmf/services/appointment/internal/adapter/handler"
	"tmf/services/appointment/internal/adapter/health"
	"tmf/services/appointment/internal/adapter/httpserver"
	"tmf/services/appointment/internal/adapter/publisher"
	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/adapter/worker"
	"tmf/services/appointment/internal/usecase"
)

const (
	// eventsExchange is the topic exchange the events are published to (declared in
	// scripts/rabbitmq/definitions.json, with the queue the completion event is bound to).
	eventsExchange = "ex.domain.workforce"
	// publisherConnectionName is the name the relay's connection shows in the broker's management UI.
	publisherConnectionName = "tmf-appointment-publisher"
	// connectionName is the name the consumer's connection shows in the broker's management UI.
	connectionName = "tmf-appointment"
	// orderExchange is where Order Management publishes evt.order.management.cancelled, and
	// orderCancelQueue the queue this service consumes it from (scripts/rabbitmq/definitions.json):
	// a cancelled product order releases the technician slot booked for it.
	orderExchange    = "ex.domain.order"
	orderCancelQueue = "q.appointment.order.cancel"

	// customerExchange is where Customer Management publishes evt.customer.deleted, and
	// defaultErasureQueue the service's own durable queue for it (a queue per service, so one
	// service's failure never blocks another's erasure; docs/architecture/PERSONAL_DATA.md 4.3).
	// The queue, its dead-letter exchange and DLQ and the binding are provisioned in
	// scripts/rabbitmq/definitions.json; APPOINTMENT_ERASURE_QUEUE overrides the name.
	customerExchange    = "customer.events"
	evtCustomerDeleted  = "evt.customer.deleted"
	defaultErasureQueue = "q.appointment.customer.erasure"
)

// Seams for tests: the process exit, the migration run, the listener and the broker publisher, so
// run's failure paths can be reached without breaking a live database, the port can be
// kernel-assigned and no broker is needed.
var (
	// clock is the time source of the use case (moved by APPOINTMENT_STANDIN_CLOCK_OFFSET); a seam
	// so a test can reach the start of a slot booked days ahead.
	clock = time.Now
	// seedFixtureCrew loads the stand-in's fixture crew; a seam so its failure can be reached.
	seedFixtureCrew = seedCrew
	exit            = os.Exit
	migrate         = repository.Migrate
	listen          = httpserver.Listen
	newPublisher    = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newConsumerFunc  = rabbitmq.NewConsumerWithConnection
)

// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test can
// observe it. outboxPruneInterval is how often it looks, a variable so a test can shorten it.
var (
	runOutboxPruner     = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	outboxPruneInterval = time.Hour
)

// defaultOutboxRetention is how long a published outbox row is kept, unless
// APPOINTMENT_OUTBOX_RETENTION says otherwise.
const defaultOutboxRetention = 7 * 24 * time.Hour

// messageTimeout bounds one delivery of a consumer message (the erase included). The workforce
// timeout plus the cancel transaction must fit in it (readWorkforceConfig checks).
const messageTimeout = 30 * time.Second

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
// DB_URL and RABBITMQ_URL (both required), AUTH_ISSUER_URL and AUTH_AUDIENCE (both required, see
// pkg/apiauth: a service without them does not start), HTTP_PORT (default 8080), the DB_* pool settings of
// pkg/dbpool, and the field workforce adapter: APPOINTMENT_WFM_PROVIDER (default "standin", the
// only one) with APP_ENV and APPOINTMENT_WFM_ALLOW_STANDIN, plus the stand-in's
// APPOINTMENT_STANDIN_SEED_CREW and APPOINTMENT_STANDIN_CLOCK_OFFSET (see readWorkforceConfig).
func run(ctx context.Context, getEnv func(string) string) error {
	return runWith(ctx, getEnv, defaultProviders())
}

// runWith is run over an explicit table of workforce providers.
func runWith(ctx context.Context, getEnv func(string) string, providers providerTable) error {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return errors.New("DB_URL environment variable is required")
	}
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		return errors.New("RABBITMQ_URL environment variable is required")
	}
	retention, err := envconfig.PositiveDuration("APPOINTMENT_OUTBOX_RETENTION", getEnv("APPOINTMENT_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
	}
	wfm, err := readWorkforceConfig(getEnv, providers)
	if err != nil {
		return err
	}
	// The erasure keys: without ERASURE_REF_KEY the service does not start, unless APP_ENV is one of
	// dev, development, test or local (then the public development key is used and a warning logged).
	erasureKeys, err := erasure.LoadConsumerKeys(getEnv)
	if err != nil {
		return err
	}
	erasureQueue := defaultErasureQueue
	if q := getEnv("APPOINTMENT_ERASURE_QUEUE"); q != "" {
		erasureQueue = q
	}
	// The port must be an integer in 1-65535: 0 would let the kernel pick a port nothing can
	// reach. Tests that need a kernel-assigned port rewrite the address in the listen seam.
	port, err := httpport.Resolve(getEnv("HTTP_PORT"), defaultPort)
	if err != nil {
		return err
	}

	// The REST API accepts only the tokens of the configured issuer and audience: without them the
	// service does not start, so it can never serve its API unauthenticated.
	authn, err := apiauth.FromEnv(getEnv)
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

	// The workforce adapter of the configured provider (readWorkforceConfig refused an unknown one);
	// the stand-in runs over the technician tables of the service's own database and is the only
	// one that lets the technician admin API write the crew (the others answer 501 notSupported).
	repo := repository.NewRepo(db)
	wfAdapter, localCrew := providers[wfm.provider](repo)
	offset := wfm.clockOffset
	if offset != 0 {
		slog.Warn("the clock of the stand-in is moved forward: for smoke runs only", "offset", offset.String())
	}
	erasureRepo := repository.NewErasureRepo(db, erasureKeys, retention)
	tm := repository.NewTransactionManager(db)
	opts := append(workforceOptions(localCrew, wfm.timeout), usecase.WithErasureGuard(erasureRepo),
		usecase.WithClock(func() time.Time { return clock().Add(offset) }))
	uc := usecase.New(repo, tm, publisher.NewOutboxPublisher(), wfAdapter, opts...)
	eraser := usecase.NewEraseCustomer(erasureRepo, tm, uc, erasureKeys, clock).WithWorkforceTimeout(wfm.timeout)
	if wfm.seedCrew {
		if err := seedFixtureCrew(ctx, uc); err != nil {
			return err
		}
	}

	// The consumer runs on the broker connection and dies with it: the supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	orders := consumer.NewOrderEvents(uc)
	// subscribe creates one consumer and binds the handler to its routing key; a failure closes the
	// consumers made before it (closers), so a half-built set never lives on.
	subscribe := func(closers *[]func(), conn *amqp.Connection, exchange, queue, key string, h rabbitmq.ConsumerHandler) error {
		c, err := newConsumerFunc(conn, exchange, queue, rabbitmq.WithMessageTimeout(messageTimeout))
		if err != nil {
			return fmt.Errorf("failed to create consumer %s: %w", queue, err)
		}
		*closers = append(*closers, func() { _ = c.Close() })
		if err := c.Subscribe(key, h); err != nil {
			return fmt.Errorf("failed to subscribe %s to %s: %w", queue, key, err)
		}
		return nil
	}
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		var closers []func()
		stop := func() {
			for _, c := range closers {
				c()
			}
		}
		if err := subscribe(&closers, conn, orderExchange, orderCancelQueue, consumer.EvtOrderManagementCancelled, orders.HandleOrderCancelled); err != nil {
			stop()
			return nil, err
		}
		// evt.customer.deleted: erase the customer's appointments (anonymise), audit rows and outbox rows
		// in one transaction. A malformed body is dead-lettered without retries, a database failure is retried.
		if err := subscribe(&closers, conn, customerExchange, erasureQueue, evtCustomerDeleted, erasure.Handler(eraser.EraseCustomer)); err != nil {
			stop()
			return nil, err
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

	mux := http.NewServeMux()
	handler.New(uc, authn).Register(mux)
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

	slog.Info("Appointment Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
