// Command server runs the Assurance service: TMF621 trouble tickets, opened from the events of a
// failed service order and a held order (and by hand over REST), with the probes on one port and the
// relay that publishes its transactional outbox (evt.troubleticket.created and .resolved).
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
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/assurance/internal/adapter/customer"
	"tmf/services/assurance/internal/adapter/handler"
	"tmf/services/assurance/internal/adapter/metrics"
	"tmf/services/assurance/internal/adapter/publisher"
	"tmf/services/assurance/internal/adapter/repository"
	"tmf/services/assurance/internal/adapter/worker"
	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/usecase"
)

const (
	// connectionName is the name the service's connection shows in the broker's management UI.
	connectionName = "tmf-assurance"
	// publisherConnectionName is the name the relay's connection shows in the broker's management UI.
	publisherConnectionName = "tmf-assurance-publisher"
	// assuranceExchange is the topic exchange the ticket events leave by. The service order events
	// arrive on serviceExchange (queue serviceQueue) and the held order event on orderExchange (queue
	// orderQueue); the queues are provisioned in scripts/rabbitmq/definitions.json.
	assuranceExchange = "ex.domain.assurance"
	serviceExchange   = "ex.domain.service"
	serviceQueue      = "q.assurance.service"
	orderExchange     = "ex.domain.order"
	orderQueue        = "q.assurance.order"
	// orderSLAQueue feeds the B2B order level SLA clock (created, reviewed, fulfilment changed, cancelled,
	// all from ex.domain.order), with its own dead-letter chain so an order event that cannot be
	// classified never blocks the credit review tickets.
	orderSLAQueue = "q.assurance.order.sla"
)

// The GDPR erasure consumer (docs/architecture/PERSONAL_DATA.md s.4.3): evt.customer.deleted on the
// exchange customer.events, on the service's own durable queue (a queue per service, so one
// service's failure never blocks another's erasure) named by ASSURANCE_ERASURE_QUEUE, normally
// q.assurance.customer.erasure, with its dead-letter exchange and DLQ in
// scripts/rabbitmq/definitions.json. It is off while the variable is unset: the chart, compose and
// gitops must provision ERASURE_REF_KEY and the queue first (services/assurance/docs/ARCHITECTURE.md,
// "GDPR erasure"), because the broker declares queues passively and a queue missing there would
// stop the consumers.
const (
	erasureQueueEnv    = "ASSURANCE_ERASURE_QUEUE"
	erasureExchange    = "customer.events"
	evtCustomerDeleted = "evt.customer.deleted"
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
	// newRPCClient builds the Customer Management query client (its own broker connection: the
	// consumers' one is rebuilt on reconnect, the RPC client reconnects itself).
	newRPCClient = func(url string) (rpcClient, error) {
		c, err := rabbitmq.NewRPCClient(url, rabbitmq.WithConnectionName(connectionName+"-rpc"))
		if err != nil {
			return nil, err
		}
		return c, nil
	}
	newPublisher = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
)

// rpcClient is what run needs from the RPC client.
type rpcClient interface {
	customer.Requester
	Close() error
}

// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test can
// observe it. outboxPruneInterval is how often it looks, a variable so a test can shorten it.
var (
	runOutboxPruner     = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	outboxPruneInterval = time.Hour
)

// defaultSLAInterval is how often the SLA monitor looks, unless ASSURANCE_SLA_INTERVAL says otherwise.
const defaultSLAInterval = 30 * time.Second

// defaultOutboxRetention is how long a published outbox row is kept, unless
// ASSURANCE_OUTBOX_RETENTION says otherwise.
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
// DB_URL and RABBITMQ_URL (both required), AUTH_ISSUER_URL and AUTH_AUDIENCE (both required, see
// pkg/apiauth: a service without them does not start), HTTP_PORT (default 8080), ASSURANCE_OUTBOX_RETENTION,
// the SLA clocks (ASSURANCE_SLA_RULES, ASSURANCE_ORDER_SLA_RULES, ASSURANCE_SLA_INTERVAL) and the DB_* pool settings of pkg/dbpool.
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
	// service does not start, so it can never serve its API unauthenticated.
	authn, err := apiauth.FromEnv(getEnv)
	if err != nil {
		return err
	}
	retention, err := envconfig.PositiveDuration("ASSURANCE_OUTBOX_RETENTION", getEnv("ASSURANCE_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
	}
	slaRules, err := domain.ParseSLARules(getEnv("ASSURANCE_SLA_RULES"))
	if err != nil {
		return fmt.Errorf("ASSURANCE_SLA_RULES: %w", err)
	}
	orderRules, err := domain.ParseOrderSLARules(getEnv("ASSURANCE_ORDER_SLA_RULES"))
	if err != nil {
		return fmt.Errorf("ASSURANCE_ORDER_SLA_RULES: %w", err)
	}
	erasureQueue := getEnv(erasureQueueEnv)
	slaInterval, err := envconfig.PositiveDuration("ASSURANCE_SLA_INTERVAL", getEnv("ASSURANCE_SLA_INTERVAL"), defaultSLAInterval, "30s")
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

	rpc, err := newRPCClient(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}
	defer func() { _ = rpc.Close() }()

	tm, outboxPub := repository.NewTransactionManager(db), publisher.NewOutboxPublisher()
	// With the erasure consumer on, the erasure keys are required: without ERASURE_REF_KEY the
	// service does not start, unless APP_ENV is one of dev, development, test or local (then the
	// public development key is used and a warning logged). The ticket guard reads the ledger the
	// consumer writes, so it is on with it.
	ucOpts := []usecase.Option{usecase.WithSLARules(slaRules)}
	var eraser *usecase.EraseCustomer
	if erasureQueue != "" {
		erasureKeys, err := erasure.LoadConsumerKeys(getEnv)
		if err != nil {
			return err
		}
		erasureRepo := repository.NewErasureRepo(db, erasureKeys, retention)
		ucOpts = append(ucOpts, usecase.WithErasureGuard(erasureRepo))
		eraser = usecase.NewEraseCustomer(erasureRepo, tm, erasureKeys, time.Now)
	} else {
		slog.Warn(erasureQueueEnv + " is not set: evt.customer.deleted is not consumed, a deleted customer's tickets are not erased")
	}
	uc := usecase.New(repository.NewRepo(db), tm, outboxPub, ucOpts...)
	orderSLARepo := repository.NewOrderSLARepo(db)
	orderSLA := usecase.NewOrderSLA(orderSLARepo, tm, outboxPub, customer.New(rpc),
		usecase.WithOrderSLARules(orderRules))
	events := handler.NewEvents(uc)
	orderEvents := handler.NewOrderEvents(orderSLA)

	// The consumers run on the broker connection and die with it: the supervisor builds them on the
	// first connection and rebuilds them on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		var closers []func()
		closeAll := func() {
			for _, c := range closers {
				c()
			}
		}
		type subscription struct {
			key    string
			handle rabbitmq.ConsumerHandler
		}
		inputs := []struct {
			exchange, queue string
			subs            []subscription
		}{
			{serviceExchange, serviceQueue, []subscription{{domain.EvtServiceOrderStateChanged, events.HandleServiceOrderStateChanged}}},
			{orderExchange, orderQueue, []subscription{{domain.EvtOrderManagementHeld, events.HandleOrderHeld}}},
			{orderExchange, orderSLAQueue, []subscription{
				{domain.EvtOrderManagementCreated, orderEvents.HandleOrderCreated},
				{domain.EvtOrderManagementReviewed, orderEvents.HandleOrderReviewed},
				{domain.EvtOrderFulfilmentChanged, orderEvents.HandleFulfilmentChanged},
				{domain.EvtOrderManagementCancelled, orderEvents.HandleOrderCancelled},
			}},
		}
		if eraser != nil {
			// evt.customer.deleted: erase the customer's tickets (free text and customer link), audit
			// rows and outbox rows in one transaction. A malformed body is dead-lettered without
			// retries, a database failure is retried.
			inputs = append(inputs, struct {
				exchange, queue string
				subs            []subscription
			}{erasureExchange, erasureQueue, []subscription{{evtCustomerDeleted, erasure.Handler(eraser.EraseCustomer)}}})
		}
		for _, in := range inputs {
			c, err := newConsumerFunc(conn, in.exchange, in.queue, rabbitmq.WithMessageTimeout(30*time.Second))
			if err != nil {
				closeAll()
				return nil, fmt.Errorf("failed to create consumer %s: %w", in.queue, err)
			}
			closers = append(closers, func() { _ = c.Close() })
			for _, sub := range in.subs {
				if err := c.Subscribe(sub.key, sub.handle); err != nil {
					closeAll()
					return nil, fmt.Errorf("failed to subscribe %s to %s: %w", in.queue, sub.key, err)
				}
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

	// One HTTP server on one mux: the probes (/healthz is liveness, /readyz and /health report the
	// database, the broker connection and the consumers) and /metrics are the only open paths; every other path,
	// the REST API under /tmf-api/ and an unknown one alike, is behind the token check (a 401 without
	// a valid token, so an unknown path is not a map of the API).
	mux := http.NewServeMux()
	handler.NewREST(uc, authn).Register(mux)
	probes := health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler()
	for _, p := range []string{"GET /healthz", "GET /readyz", "GET /health"} {
		mux.Handle(p, probes)
	}
	// /metrics is open like the probes (the gauges are counts and an age, no personal data): the
	// pending order SLA rows and the age of the oldest, read at scrape time.
	mux.Handle("GET /metrics", metrics.Handler(orderSLARepo))
	srv, err := listen(":"+port, handler.Middleware(mux, logger))
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	// Run waits for the relay before returning, so no tick is left running against the pool or the
	// publisher closed by the defers above (deferred last, run first).
	outboxDone, prunerDone, slaDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	outboxWorker := worker.NewOutboxWorker(db, pub, assuranceExchange)
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(ctx)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(ctx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()
	go func() {
		defer close(slaDone)
		worker.NewSLAMonitor(usecase.Monitors{uc, orderSLA, usecase.NewPendingStarts(orderSLA)}, slaInterval).Run(ctx)
	}()
	defer func() { <-outboxDone; <-prunerDone; <-slaDone }()

	slog.Info("SLA rules", "rules", slaRules.String(), "orderRules", orderRules.String(), "interval", slaInterval.String())
	slog.Info("Assurance Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
