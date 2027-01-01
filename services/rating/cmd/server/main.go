// Command server runs the Rating service: it rates the items of every completed order, recurring
// and one-time, into charge records on the customer's billing account (TMF678
// appliedCustomerBillingRate), and rates the usage records a usage source posts (TMF635, priced by
// Pricing), with the API and the probes on one port, and the relay that publishes its transactional
// outbox (evt.billing.charge.created, one per charge it stores).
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
	"tmf/services/rating/internal/adapter/accounts"
	"tmf/services/rating/internal/adapter/handler"
	"tmf/services/rating/internal/adapter/orders"
	"tmf/services/rating/internal/adapter/pricing"
	"tmf/services/rating/internal/adapter/publisher"
	"tmf/services/rating/internal/adapter/repository"
	"tmf/services/rating/internal/adapter/worker"
	"tmf/services/rating/internal/core/ports"
	"tmf/services/rating/internal/usecase"
)

const (
	// connectionName is the name the service's connection shows in the broker's management UI.
	connectionName = "tmf-rating"
	// publisherConnectionName is the name of the outbox relay's own connection.
	publisherConnectionName = "tmf-rating-publisher"
	// orderExchange is the exchange Order Management publishes its events to, and ratingQueue the
	// queue bound to its completed event (scripts/rabbitmq/definitions.json).
	orderExchange = "ex.domain.order"
	ratingQueue   = "q.rating"
	// customerExchange is the exchange Customer Management publishes evt.customer.deleted to, and
	// erasureQueue this service's own durable queue bound to it, with a dead-letter exchange and DLQ
	// (docs/architecture/PERSONAL_DATA.md s.4.3; scripts/rabbitmq/definitions.json).
	customerExchange   = "customer.events"
	evtCustomerDeleted = "evt.customer.deleted"
	erasureQueue       = "q.rating.customer.erasure"
	// erasureQueueEnv names the queue the erasure is consumed from; unset, the consumer is off (the
	// service is rolled out with RABBITMQ_PASSIVE_DECLARE=true, so the queue must exist first).
	erasureQueueEnv = "RATING_ERASURE_QUEUE"
	// defaultOutboxRetention is how long a published outbox row is kept, unless
	// RATING_OUTBOX_RETENTION says otherwise.
	defaultOutboxRetention = 7 * 24 * time.Hour
	// pricingScope is the scope of the token Rating presents to Pricing to price usage.
	pricingScope = "usage:price"
	// orderScope is the scope of the token Rating presents to Order Management to read the order an
	// operator asks it to rate by hand (TMF622 GET productOrder/{id}, any customer's order).
	orderScope = "order:read:any"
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
	// runOutboxPruner runs the pruner of published outbox rows until ctx ends; a seam so a test can
	// observe it. outboxPruneInterval is how often it looks, a variable so a test can shorten it.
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
// DB_URL and RABBITMQ_URL (both required), RATING_ERASURE_QUEUE (the queue evt.customer.deleted is consumed
// from, normally q.rating.customer.erasure; unset, the erasure consumer is off), ERASURE_REF_KEY (required unless APP_ENV is dev, development,
// test or local), AUTH_ISSUER_URL and AUTH_AUDIENCE (both required, see
// pkg/apiauth: a service without them does not start), HTTP_PORT (default 8080) and the DB_* pool settings of
// pkg/dbpool and RATING_OUTBOX_RETENTION (how long published outbox rows are kept, default 168h).
// Optional: PRICING_URL (usage rating), ACCOUNT_PAYMENT_URL (billing account lookup) and
// ORDER_MANAGEMENT_URL (rating an order by hand; see orderSource).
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
	retention, err := envconfig.PositiveDuration("RATING_OUTBOX_RETENTION", getEnv("RATING_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
	}
	// The port must be an integer in 1-65535: 0 would let the kernel pick a port nothing can
	// reach. Tests that need a kernel-assigned port rewrite the address in the listen seam.
	port, err := httpport.Resolve(getEnv("HTTP_PORT"), defaultPort)
	if err != nil {
		return err
	}

	// The erasure keys: without ERASURE_REF_KEY the service does not start, unless APP_ENV is one of
	// dev, development, test or local (then the public development key is used and a warning logged).
	erasureKeys, err := erasure.LoadConsumerKeys(getEnv)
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

	pricer, err := usagePricer(getEnv)
	if err != nil {
		return err
	}
	// The publisher dials and redials its own connection, so publishing resumes after a broker
	// connection loss; the events wait in outbox_events meanwhile.
	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	resolver, err := accountResolver(getEnv)
	if err != nil {
		return err
	}
	opts := []usecase.Option{}
	if resolver != nil {
		opts = append(opts, usecase.WithAccounts(resolver))
	}
	orderSrc, err := orderSource(getEnv)
	if err != nil {
		return err
	}
	if orderSrc != nil {
		opts = append(opts, usecase.WithOrders(orderSrc))
	}
	uc := usecase.New(repository.NewRepo(db, repository.WithErasureKeys(erasureKeys)), repository.NewTransactionManager(db),
		pricer, publisher.NewOutboxPublisher(), opts...)
	eraser := repository.NewEraser(db, erasureKeys, retention)
	events := handler.NewEvents(uc)
	erasureFrom := getEnv(erasureQueueEnv)

	// The consumer runs on the broker connection and dies with it: the supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, orderExchange, ratingQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", ratingQueue, err)
		}
		if err := c.Subscribe(rabbitmq.EvtOrderManagementCompleted, events.HandleOrderCompleted); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", ratingQueue, rabbitmq.EvtOrderManagementCompleted, err)
		}
		stop := func() { _ = c.Close() }
		if erasureFrom == "" {
			return stop, nil
		}
		// evt.customer.deleted: anonymise the customer's charges, redact the audit rows and scrub the
		// outbox rows in one transaction. A malformed body is dead-lettered without retries, a
		// database failure is retried.
		ec, err := newConsumerFunc(conn, customerExchange, erasureFrom, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			stop()
			return nil, fmt.Errorf("failed to create consumer %s: %w", erasureFrom, err)
		}
		if err := ec.Subscribe(evtCustomerDeleted, erasure.Handler(eraser.EraseCustomer)); err != nil {
			_ = ec.Close()
			stop()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", erasureFrom, evtCustomerDeleted, err)
		}
		return func() { _ = ec.Close(); stop() }, nil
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
	// the API under /tmf-api/ and an unknown one alike, is behind the token check (a 401 without a
	// valid token, so an unknown path is not a map of the API).
	mux := http.NewServeMux()
	handler.NewREST(uc, authn).Register(mux)
	probes := health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler()
	for _, p := range []string{"GET /healthz", "GET /readyz", "GET /health"} {
		mux.Handle(p, probes)
	}
	srv, err := listen(":"+port, handler.Middleware(mux, logger))
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	// Run waits for the relay before returning, so no tick is left running against the pool or the
	// publisher closed by the defers above (deferred last, run first).
	outboxDone, prunerDone := make(chan struct{}), make(chan struct{})
	outboxWorker := worker.NewOutboxWorker(db, pub, publisher.ExchangeBilling)
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(ctx)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(ctx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()
	defer func() { <-outboxDone; <-prunerDone }()

	slog.Info("Rating Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}

// accountResolver builds the client of Account Payment that names a charge's TMF666 billing
// account, from ACCOUNT_PAYMENT_URL (an absolute http or https URL). Without it the service starts
// and charges name the customer id, as before the lookup existed.
func accountResolver(getEnv func(string) string) (ports.AccountResolver, error) {
	base := getEnv("ACCOUNT_PAYMENT_URL")
	if base == "" {
		slog.Warn("ACCOUNT_PAYMENT_URL is not set: charges name the customer id, not the TMF666 billing account")
		return nil, nil
	}
	return accounts.New(base, nil)
}

// usagePricer builds the client of Pricing that usage rating needs, from PRICING_URL (an absolute
// http or https URL). Without PRICING_URL it returns nil and the service refuses usage records
// (503); the order charges do not need Pricing. With it, the client-credentials settings are
// required (Pricing only answers a bearer token): AUTH_TOKEN_URL, AUTH_AUDIENCE and
// PRICING_CLIENT_ID, with PRICING_CLIENT_SECRET (optional for the dev-auth issuer).
func usagePricer(getEnv func(string) string) (ports.UsagePricer, error) {
	base := getEnv("PRICING_URL")
	if base == "" {
		slog.Warn("PRICING_URL is not set: usage records are refused")
		return nil, nil
	}
	for _, k := range []string{"AUTH_TOKEN_URL", "AUTH_AUDIENCE", "PRICING_CLIENT_ID"} {
		if getEnv(k) == "" {
			return nil, fmt.Errorf("%s is required with PRICING_URL: Pricing only answers a bearer token", k)
		}
	}
	tokens := &apiauth.ClientCredentials{
		TokenURL: getEnv("AUTH_TOKEN_URL"), Audience: getEnv("AUTH_AUDIENCE"), Scope: pricingScope,
		ClientID: getEnv("PRICING_CLIENT_ID"), ClientSecret: getEnv("PRICING_CLIENT_SECRET"),
	}
	return pricing.New(base, tokens, nil)
}

// orderSource builds the client of Order Management that rating an order by hand needs (the
// operator's POST orderRating names an order id and rates; customer, items and prices come from the
// stored order), from ORDER_MANAGEMENT_URL (an absolute http or https URL). Without it the endpoint
// is off and answers 501, and nothing else changes. With it, the client-credentials settings are
// required (Order Management only answers a bearer token): AUTH_TOKEN_URL, AUTH_AUDIENCE and
// ORDER_MANAGEMENT_CLIENT_ID, with ORDER_MANAGEMENT_CLIENT_SECRET (optional for the dev-auth issuer).
func orderSource(getEnv func(string) string) (ports.OrderSource, error) {
	base := getEnv("ORDER_MANAGEMENT_URL")
	if base == "" {
		slog.Warn("ORDER_MANAGEMENT_URL is not set: rating an order by hand (POST orderRating) is refused")
		return nil, nil
	}
	for _, k := range []string{"AUTH_TOKEN_URL", "AUTH_AUDIENCE", "ORDER_MANAGEMENT_CLIENT_ID"} {
		if getEnv(k) == "" {
			return nil, fmt.Errorf("%s is required with ORDER_MANAGEMENT_URL: Order Management only answers a bearer token", k)
		}
	}
	tokens := &apiauth.ClientCredentials{
		TokenURL: getEnv("AUTH_TOKEN_URL"), Audience: getEnv("AUTH_AUDIENCE"), Scope: orderScope,
		ClientID: getEnv("ORDER_MANAGEMENT_CLIENT_ID"), ClientSecret: getEnv("ORDER_MANAGEMENT_CLIENT_SECRET"),
	}
	return orders.New(base, tokens, nil)
}
