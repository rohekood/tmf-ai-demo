// Command server runs the Billing and Invoicing service: the bill run that turns the charges
// Rating recorded on a billing account into a TMF678 CustomerBill, and the read API of the bills,
// with the probes on one port, and the relay that publishes its transactional outbox (evt.bill.issued)
// to RabbitMQ.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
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
	"tmf/services/billing-invoicing/internal/adapter/collectionclient"
	"tmf/services/billing-invoicing/internal/adapter/handler"
	"tmf/services/billing-invoicing/internal/adapter/orderclient"
	"tmf/services/billing-invoicing/internal/adapter/paymentclient"
	"tmf/services/billing-invoicing/internal/adapter/publisher"
	"tmf/services/billing-invoicing/internal/adapter/ratingclient"
	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/adapter/tokenrefresh"
	"tmf/services/billing-invoicing/internal/adapter/worker"
	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
	"tmf/services/billing-invoicing/internal/usecase"
)

const (
	// ratingTimeout bounds each request to Rating, paymentTimeout each one to Account Payment.
	ratingTimeout  = 15 * time.Second
	paymentTimeout = 15 * time.Second
	// orderTimeout bounds each lookup of an order in Order Management (a bill run makes at most a
	// few, before its transaction).
	orderTimeout = 5 * time.Second
	// eventsExchange is the topic exchange the events are published to (declared in
	// scripts/rabbitmq/definitions.json, with the queue the bill event is bound to).
	eventsExchange = "ex.domain.billing"
	// publisherConnectionName is the name the relay's connection shows in the broker's management UI,
	// connectionName the one of the consumer's.
	publisherConnectionName = "tmf-billing-invoicing-publisher"
	connectionName          = "tmf-billing-invoicing"
	// orderExchange is where Order Management publishes evt.order.management.termination.requested
	// and evt.order.management.completed, Account Payment evt.payment.refunded, and terminationQueue the queue this service consumes all
	// three from (scripts/rabbitmq/definitions.json; the name is the queue's, it predates the other events).
	orderExchange    = "ex.domain.order"
	terminationQueue = "q.billing.invoicing"
	// defaultOutboxRetention is how long a published outbox row is kept, unless
	// BILLING_INVOICING_OUTBOX_RETENTION says otherwise.
	defaultOutboxRetention = 7 * 24 * time.Hour
	// defaultCollectionInterval is how often a replica looks for bills to charge, unless
	// BILL_COLLECTION_INTERVAL says otherwise.
	defaultCollectionInterval = 15 * time.Second
)

// The GDPR erasure consumer (docs/architecture/PERSONAL_DATA.md s.4.3): evt.customer.deleted on the
// exchange customer.events, on the service's own durable queue (a queue per service, so one
// service's failure never blocks another's erasure) named by BILLING_INVOICING_ERASURE_QUEUE,
// normally q.billing-invoicing.customer.erasure, with its dead-letter exchange and DLQ in
// scripts/rabbitmq/definitions.json. It is off while the variable is unset: the chart, compose and
// tmf-gitops must provision ERASURE_REF_KEY and the queue first (services/billing-invoicing/docs/ARCHITECTURE.md,
// "GDPR erasure"), because the broker declares queues passively and a queue missing there would
// stop the consumers.
const (
	erasureQueueEnv    = "BILLING_INVOICING_ERASURE_QUEUE"
	erasureExchange    = "customer.events"
	evtCustomerDeleted = "evt.customer.deleted"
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
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newConsumerFunc  = rabbitmq.NewConsumerWithConnection
	// collectionLease and collectionBackoff are the collection worker's lease on a claimed bill and
	// its wait before a failed attempt is retried: seams so a test can watch a dead worker's claim
	// being taken over and a retry, which take minutes at the defaults.
	collectionLease   = usecase.DefaultCollectionLease
	collectionBackoff = domain.CollectionBackoff
	// logOutput is where the service logs (a test reads it to see what the service said at start).
	logOutput io.Writer = os.Stdout
	// clock is the service's time, a seam so a test can run bills of successive periods.
	clock = time.Now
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

// ratingScope is the scope Rating needs to read the charges of any billing account.
const ratingScope = "charge:read:any"

// ratingCredential is the client-credentials token source for Rating's charge API, built from the
// environment; a missing token URL, audience or client id is an error.
func ratingCredential(getEnv func(string) string) (*apiauth.ClientCredentials, error) {
	for _, k := range []string{"AUTH_TOKEN_URL", "AUTH_AUDIENCE", "RATING_CLIENT_ID"} {
		if getEnv(k) == "" {
			return nil, fmt.Errorf("%s environment variable is required: Rating only answers a bearer token", k)
		}
	}
	return &apiauth.ClientCredentials{
		TokenURL: getEnv("AUTH_TOKEN_URL"), Audience: getEnv("AUTH_AUDIENCE"), Scope: ratingScope,
		ClientID: getEnv("RATING_CLIENT_ID"), ClientSecret: getEnv("RATING_CLIENT_SECRET"),
	}, nil
}

// orderScope is the scope Order Management's productOrder read needs for an order of any customer.
const orderScope = "order:read:any"

// orderSource builds the client that looks up the checkout saga of an order completed before Billing
// recorded it from the event (usecase.backfillOrders), from ORDER_MANAGEMENT_URL. It is optional:
// without the URL there is no backfill and such an order stays held back. With it,
// ORDER_MANAGEMENT_CLIENT_ID (and _SECRET) is required, as are the token URL and audience Rating's
// credential needs: Order Management answers a bearer token only. The result is nil without a URL.
func orderSource(getEnv func(string) string) (ports.OrderSource, error) {
	base := getEnv("ORDER_MANAGEMENT_URL")
	if base == "" {
		return nil, nil
	}
	if !httpURL(base) {
		return nil, errors.New("ORDER_MANAGEMENT_URL must be an http(s) URL")
	}
	for _, k := range []string{"AUTH_TOKEN_URL", "AUTH_AUDIENCE", "ORDER_MANAGEMENT_CLIENT_ID"} {
		if getEnv(k) == "" {
			return nil, fmt.Errorf("%s environment variable is required with ORDER_MANAGEMENT_URL: Order Management only answers a bearer token", k)
		}
	}
	return orderclient.New(base, orderTimeout, renewing(&apiauth.ClientCredentials{
		TokenURL: getEnv("AUTH_TOKEN_URL"), Audience: getEnv("AUTH_AUDIENCE"), Scope: orderScope,
		ClientID: getEnv("ORDER_MANAGEMENT_CLIENT_ID"), ClientSecret: getEnv("ORDER_MANAGEMENT_CLIENT_SECRET"),
	})), nil
}

// renewing makes the credential a token source that drops its cached token when a service refuses it
// (a 401): apiauth keeps a token until shortly before its expiry, so one revoked or rotated at the
// issuer would otherwise fail every call until then. Each renewal is a new credential with c's settings.
func renewing(c *apiauth.ClientCredentials) *tokenrefresh.Renewing {
	return tokenrefresh.New(func() tokenrefresh.Source {
		return &apiauth.ClientCredentials{TokenURL: c.TokenURL, Audience: c.Audience, Scope: c.Scope,
			ClientID: c.ClientID, ClientSecret: c.ClientSecret, Client: c.Client}
	})
}

// collectionScope is the scope Account Payment's billCollection operation needs: it charges the
// bill of any customer to the payment method on file, so the credential is Billing's own and carries
// nothing else.
const collectionScope = "payment:collect:any"

// collectionCredential is the client-credentials token source for Account Payment's collection of a
// bill, built from the environment; a missing token URL, audience or client id is an error (a bill
// that cannot be charged is a bill nobody pays).
func collectionCredential(getEnv func(string) string) (*apiauth.ClientCredentials, error) {
	for _, k := range []string{"AUTH_TOKEN_URL", "AUTH_AUDIENCE", "ACCOUNT_PAYMENT_CLIENT_ID"} {
		if getEnv(k) == "" {
			return nil, fmt.Errorf("%s environment variable is required: Account Payment only collects a bill for a bearer token", k)
		}
	}
	return &apiauth.ClientCredentials{
		TokenURL: getEnv("AUTH_TOKEN_URL"), Audience: getEnv("AUTH_AUDIENCE"), Scope: collectionScope,
		ClientID: getEnv("ACCOUNT_PAYMENT_CLIENT_ID"), ClientSecret: getEnv("ACCOUNT_PAYMENT_CLIENT_SECRET"),
	}, nil
}

// collectionEnabled reads BILL_COLLECTION_ENABLED, the switch of the collection worker: off unless
// it says true, because charging a customer's card without their action (an off-session charge)
// needs the customer's agreement to it and its wording and evidence are not decided yet. An empty
// value is off; anything that is not a boolean is an error (a typo must not leave charging on or
// off by accident).
func collectionEnabled(raw string) (bool, error) {
	if raw == "" {
		return false, nil
	}
	on, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("BILL_COLLECTION_ENABLED must be true or false, got %q", raw)
	}
	return on, nil
}

// httpURL reports whether raw is an http(s) URL with a host.
func httpURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// run wires the service and blocks until ctx is cancelled. It returns an error instead of
// exiting so every startup failure path is testable. Configuration comes from the environment:
// DB_URL, RATING_URL (the base URL of the Rating service), ACCOUNT_PAYMENT_URL (the base URL of the
// Account Payment service, which the bill run reads the customer's payments from) and RABBITMQ_URL (all required),
// AUTH_ISSUER_URL and AUTH_AUDIENCE (both required, see pkg/apiauth: a service without them does not start),
// AUTH_TOKEN_URL (the issuer's token endpoint) and RATING_CLIENT_ID, RATING_CLIENT_SECRET (the credential it reads
// Rating's charges with; the secret is empty for the dev-auth issuer), ACCOUNT_PAYMENT_CLIENT_ID (required) and
// ACCOUNT_PAYMENT_CLIENT_SECRET (the credential its collection worker charges each issued bill through Account
// Payment with, scope payment:collect:any), BILL_COLLECTION_ENABLED (true to start the collection worker; default false:
// bills are not charged until it is set) and BILL_COLLECTION_INTERVAL (how often a replica looks for bills to
// charge, default 15s), DUNNING_ENABLED (true to start the dunning worker; default false) with its
// DUNNING_* schedule (see dunningFromEnv),
// BILLING_INVOICING_ERASURE_QUEUE (the queue of the GDPR erasure consumer; the consumer is off while unset),
// HTTP_PORT (default 8080), BILLING_INVOICING_OUTBOX_RETENTION (how long published outbox rows are
// kept, default 168h) and the DB_* pool settings of pkg/dbpool. A bill run never waits for the
// broker: the relay publishes its events afterwards, and the consumers only record (which products
// ended, which saga paid for which order).
func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(logOutput, nil))
	slog.SetDefault(logger)

	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return errors.New("DB_URL environment variable is required")
	}
	ratingURL := getEnv("RATING_URL")
	if ratingURL == "" {
		return errors.New("RATING_URL environment variable is required")
	}
	paymentURL := getEnv("ACCOUNT_PAYMENT_URL")
	if paymentURL == "" {
		return errors.New("ACCOUNT_PAYMENT_URL environment variable is required")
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
	// Rating answers a bearer token only: the service reads its charges as itself, so a bill run
	// never runs without a credential (it would answer chargesUnavailable every time).
	ratingTokens, err := ratingCredential(getEnv)
	if err != nil {
		return err
	}
	collectionTokens, err := collectionCredential(getEnv)
	if err != nil {
		return err
	}
	orders, err := orderSource(getEnv)
	if err != nil {
		return err
	}
	collectionEvery, err := envconfig.PositiveDuration("BILL_COLLECTION_INTERVAL", getEnv("BILL_COLLECTION_INTERVAL"), defaultCollectionInterval, "15s")
	if err != nil {
		return err
	}
	collectionOn, err := collectionEnabled(getEnv("BILL_COLLECTION_ENABLED"))
	if err != nil {
		return err
	}
	dunning, err := dunningFromEnv(getEnv)
	if err != nil {
		return err
	}
	if !httpURL(ratingURL) {
		return errors.New("RATING_URL must be an http(s) URL")
	}
	if !httpURL(paymentURL) {
		return errors.New("ACCOUNT_PAYMENT_URL must be an http(s) URL")
	}
	// With the erasure consumer on, the erasure keys are required: without ERASURE_REF_KEY the
	// service does not start, unless APP_ENV is one of dev, development, test or local (then the
	// public development key is used and a warning logged).
	erasureQueue := getEnv(erasureQueueEnv)
	var erasureKeys *erasure.Keys
	if erasureQueue != "" {
		if erasureKeys, err = erasure.LoadConsumerKeys(getEnv); err != nil {
			return err
		}
	} else {
		slog.Warn(erasureQueueEnv + " is not set: evt.customer.deleted is not consumed, a deleted customer's outbox rows are not scrubbed")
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

	repo := repository.NewRepo(db)
	dunningPub := publisher.NewOutboxPublisher()
	uc := usecase.New(repo, repository.NewTransactionManager(db), ratingclient.New(ratingURL, ratingTimeout, renewing(ratingTokens)),
		paymentclient.New(paymentURL, paymentTimeout), dunningPub).WithClock(clock).
		WithDunning(dunning.policy, repo, dunningPub).
		WithOrderSource(orders).
		WithCollector(collectionclient.New(paymentURL, paymentTimeout, renewing(collectionTokens))).
		WithCollectionClaims(collectionLease, usecase.DefaultCollectionBatch).WithCollectionBackoff(collectionBackoff)

	// The consumer runs on the broker connection and dies with it: the supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	events := handler.NewEvents(uc)
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, orderExchange, terminationQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", terminationQueue, err)
		}
		if err := c.Subscribe(rabbitmq.EvtOrderManagementTerminationRequested, events.HandleTerminationRequested); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", terminationQueue, rabbitmq.EvtOrderManagementTerminationRequested, err)
		}
		if err := c.Subscribe(rabbitmq.EvtOrderManagementCompleted, events.HandleOrderCompleted); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", terminationQueue, rabbitmq.EvtOrderManagementCompleted, err)
		}
		if err := c.Subscribe(rabbitmq.EvtPaymentRefunded, events.HandlePaymentRefunded); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", terminationQueue, rabbitmq.EvtPaymentRefunded, err)
		}
		closeAll := func() { _ = c.Close() }
		if erasureKeys != nil {
			// evt.customer.deleted: scrub the outbox rows naming the customer, write the tombstone
			// and queue the confirmation in one transaction. A malformed body is dead-lettered
			// without retries, a database failure is retried.
			eraser := repository.NewEraser(sqlDB, erasureKeys, retention)
			erasing, err := newConsumerFunc(conn, erasureExchange, erasureQueue, rabbitmq.WithMessageTimeout(30*time.Second))
			if err != nil {
				closeAll()
				return nil, fmt.Errorf("failed to create consumer %s: %w", erasureQueue, err)
			}
			closeAll = func() { _ = c.Close(); _ = erasing.Close() }
			if err := erasing.Subscribe(evtCustomerDeleted, erasure.Handler(eraser.EraseCustomer)); err != nil {
				closeAll()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", erasureQueue, evtCustomerDeleted, err)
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
	// database, the broker connection and the consumer) are the only open paths; every other path,
	// the API under /tmf-api/ and an unknown one alike, is behind the token check (a 401 without a
	// valid token, so an unknown path is not a map of the API).
	mux := http.NewServeMux()
	handler.NewREST(uc, authn).WithPaymentTerms(dunning.policy).Register(mux)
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
	outboxDone, prunerDone, collectDone, dunningDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	outboxWorker := worker.NewOutboxWorker(db, pub, eventsExchange)
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(ctx)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(ctx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()
	// The collection worker charges the issued bills (docs: ARCHITECTURE.md s.4b); every replica runs
	// one, but only when BILL_COLLECTION_ENABLED says so: off, the bills still get their pending
	// collection and nothing is charged.
	if collectionOn {
		slog.Info("bill collection is enabled: issued bills are charged to the payment method on file", "interval", collectionEvery)
		go func() {
			defer close(collectDone)
			worker.NewCollectionWorker(uc, collectionEvery).Start(ctx)
		}()
	} else {
		slog.Warn("bill collection is disabled (BILL_COLLECTION_ENABLED is not true): issued bills wait pending and are not charged")
		close(collectDone)
	}
	// The dunning worker reminds about, and asks to suspend for, the bills that stay unpaid
	// (ARCHITECTURE.md s.4c); off unless DUNNING_ENABLED says so.
	if dunning.enabled {
		slog.Info("dunning is enabled: overdue bills are reminded about and a suspension is requested by the schedule", "interval", dunning.interval)
		go func() {
			defer close(dunningDone)
			worker.NewDunningWorker(uc, dunning.interval).Start(ctx)
		}()
	} else {
		slog.Warn("dunning is disabled (DUNNING_ENABLED is not true): overdue bills are not chased")
		close(dunningDone)
	}
	defer func() { <-outboxDone; <-prunerDone; <-collectDone; <-dunningDone }()

	slog.Info("Billing Invoicing Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
