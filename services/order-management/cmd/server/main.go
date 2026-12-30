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
	"tmf/services/order-management/internal/adapter/handler"
	"tmf/services/order-management/internal/adapter/productinventory"
	"tmf/services/order-management/internal/adapter/repository"
	"tmf/services/order-management/internal/adapter/worker"
	"tmf/services/order-management/internal/core/ports"
	"tmf/services/order-management/internal/usecase"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
)

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-order-management"
	publisherConnectionName = "tmf-order-management-publisher"
)

// The exchange the service consumes its commands from and publishes its events to, and the queue
// bound to it (both provisioned in scripts/rabbitmq/definitions.json).
const (
	orderExchange = "ex.domain.order"
	orderQueue    = "q.order.management"
)

// The queue that carries Service Ordering's state changes (ex.domain.service, provisioned in
// scripts/rabbitmq/definitions.json). It is its own queue: the consumer is bound to one exchange,
// and fulfilment progress must not queue behind (or hold up) the saga's commands.
const (
	serviceExchange             = "ex.domain.service"
	fulfilmentQueue             = "q.order.management.fulfilment"
	evtServiceOrderStateChanged = "evt.service.order.state.changed"
)

// The queue that carries Assurance's evt.troubleticket.resolved (ex.domain.assurance, provisioned in
// scripts/rabbitmq/definitions.json with its dead-letter exchange and queue): the resolved credit
// review ticket of a held order decides the review. Its own queue, so a poisoned ticket never holds
// up the saga's commands.
const (
	assuranceExchange        = "ex.domain.assurance"
	assuranceQueue           = "q.order.management.assurance"
	evtTroubleTicketResolved = "evt.troubleticket.resolved"
)

// The queue that carries the completed field work orders (ex.domain.workforce, provisioned in
// scripts/rabbitmq/definitions.json together with its dead-letter chain by the appointment service's
// slice): the installation visit of a product order.
const (
	workforceExchange       = "ex.domain.workforce"
	workforceCompletedQueue = "q.workforce.completed"
	evtWorkOrderCompleted   = "evt.workorder.completed"
)

// The queue that carries Customer Management's evt.customer.deleted: Order Management's own durable
// queue (a queue per service, so one service's failure never blocks another's erasure), with its
// dead-letter exchange and DLQ, provisioned in scripts/rabbitmq/definitions.json
// (docs/architecture/PERSONAL_DATA.md s.4.3).
const (
	customerExchange   = "customer.events"
	erasureQueue       = "q.order-management.customer.erasure"
	evtCustomerDeleted = "evt.customer.deleted"
)

// Seams for tests: the process exit and the RabbitMQ constructors, so run's error paths
// (constructor and Subscribe failures) can be exercised without breaking a live broker.
var (
	exit       = os.Exit
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumers' connection.
	rabbitRetryDelay = 2 * time.Second
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
	runOutbox       = func(ctx context.Context, w *worker.OutboxWorker) { w.Start(ctx) }
	runOutboxPruner = func(ctx context.Context, p *outbox.Pruner) { p.Start(ctx) }
	newConsumerFunc = rabbitmq.NewConsumerWithConnection
	// listenProbes binds the probe server; tests wrap it to learn the port the kernel assigned to
	// a test port, instead of probing for a free port and racing other processes for it.
	listenProbes = health.Listen
)

// defaultOutboxRetention is how long a PUBLISHED outbox row is kept (for diagnosis and replay)
// before the outbox pruner deletes it. No reader needs a PUBLISHED row (the redelivery lookup
// reads PENDING rows only), so the value is operational, not a correctness bound.
const defaultOutboxRetention = 7 * 24 * time.Hour

// outboxPruneInterval is how often published outbox rows are looked for; a variable so a test
// can shorten it.
var outboxPruneInterval = time.Hour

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

	// 1. Config
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = "amqp://guest:guest@localhost:5672/"
	}
	outboxRetention, err := envconfig.PositiveDuration("ORDER_MANAGEMENT_OUTBOX_RETENTION", getEnv("ORDER_MANAGEMENT_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
	if err != nil {
		return err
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

	// The REST API accepts only the tokens of the configured issuer and audience: without them the
	// service does not start, so it can never serve its API unauthenticated.
	authn, err := apiauth.FromEnv(getEnv)
	if err != nil {
		return err
	}

	// The erasure keys: without ERASURE_REF_KEY the service does not start, unless APP_ENV is one of
	// dev, development, test or local (then the public development key is used and a warning logged).
	erasureKeys, err := erasure.LoadConsumerKeys(getEnv)
	if err != nil {
		return err
	}

	products, err := productDirectory(getEnv)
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

	// 4. Infrastructure (RabbitMQ)
	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	// 5. Layers
	repo := repository.NewRepository(db, repository.WithErasureKeys(erasureKeys))
	eraser := repository.NewEraser(db, erasureKeys, outboxRetention)
	var ucOpts []usecase.Option
	if products != nil {
		ucOpts = append(ucOpts, usecase.WithProductDirectory(products))
	}
	uc := usecase.NewOrderUseCase(repo, ucOpts...)
	h := handler.NewOrderHandler(uc)

	// 6. Workers
	outboxWorker := worker.NewOutboxWorker(db, pub, orderExchange)
	outboxPruner := outbox.NewPruner(repo, outboxRetention, outboxPruneInterval)

	// 7. Listeners. They run on the broker connection and die with it: the shared consumer's
	// delivery loop ends silently and never resubscribes. The supervisor builds them on the
	// first connection and rebuilds them on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		var consumers []rabbitmq.Consumer
		stop := func() {
			for _, c := range consumers {
				_ = c.Close()
			}
		}
		// listen builds one consumer and subscribes it to its routing keys; on a failure it
		// closes everything built so far.
		type route struct {
			key    string
			handle rabbitmq.ConsumerHandler
		}
		listen := func(exchange, queue string, routes ...route) error {
			c, err := newConsumerFunc(conn, exchange, queue, rabbitmq.WithMessageTimeout(30*time.Second))
			if err != nil {
				stop()
				return fmt.Errorf("failed to create consumer %s: %w", queue, err)
			}
			consumers = append(consumers, c)
			for _, r := range routes {
				if err := c.Subscribe(r.key, r.handle); err != nil {
					stop()
					return fmt.Errorf("failed to subscribe %s to %s: %w", queue, r.key, err)
				}
			}
			return nil
		}

		// The commands and the saga's status events share the queue, and so their order (a create
		// before its cancel, and before the COMPLETED status that completes the order).
		if err := listen(orderExchange, orderQueue,
			route{rabbitmq.CmdOrderManagementCreate, h.HandleCreate},
			route{rabbitmq.CmdOrderManagementCancel, h.HandleCancel},
			route{rabbitmq.CmdOrderManagementHold, h.HandleHold},
			route{rabbitmq.CmdOrderManagementReview, h.HandleReview},
			route{rabbitmq.EvtOrderSagaStatusChanged, h.HandleSagaStatusChanged}); err != nil {
			return nil, err
		}
		// Service Ordering's state changes: recorded as the product order's fulfilment.
		if err := listen(serviceExchange, fulfilmentQueue,
			route{evtServiceOrderStateChanged, h.HandleServiceOrderStateChanged}); err != nil {
			return nil, err
		}
		// The resolved credit review tickets of Assurance: the review decision of a held order.
		if err := listen(assuranceExchange, assuranceQueue,
			route{evtTroubleTicketResolved, h.HandleTicketResolved}); err != nil {
			return nil, err
		}
		// The completed work orders of Appointment and Work Force Management: the installation visit.
		if err := listen(workforceExchange, workforceCompletedQueue,
			route{evtWorkOrderCompleted, h.HandleWorkOrderCompleted}); err != nil {
			return nil, err
		}
		// evt.customer.deleted: erase the customer's orders (anonymise), audit rows and outbox rows in one
		// transaction. A malformed body is dead-lettered without retries, a database failure is retried.
		if err := listen(customerExchange, erasureQueue,
			route{evtCustomerDeleted, erasure.Handler(eraser.EraseCustomer)}); err != nil {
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

	// One HTTP server: the TMF622 API (read and cancel, bearer token required) under /tmf-api/, the probes everywhere else
	// (/healthz is liveness, /readyz and /health report the database and the supervisor's current
	// broker connection).
	root := http.NewServeMux()
	root.Handle("/tmf-api/", handler.NewRestHandler(uc, authn).Handler())
	root.Handle("/", health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler())
	probes, err := listenProbes(":"+port, root)
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer probes.Close()

	// 8. Start. Run waits for the worker before returning, so no tick is left running against
	// the pool or the publisher closed by the defers above (deferred last, run first).
	outboxDone, outboxPrunerDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(outboxDone)
		runOutbox(ctx, outboxWorker)
	}()
	go func() {
		defer close(outboxPrunerDone)
		runOutboxPruner(ctx, outboxPruner)
	}()
	defer func() { <-outboxDone; <-outboxPrunerDone }()

	slog.Info("Order Management Service Started")
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}

// productInventoryScope is the scope of the service credential Product Inventory is read with.
const productInventoryScope = "product:read:any"

// productInventoryTimeout bounds one call to Product Inventory.
const productInventoryTimeout = 10 * time.Second

// productDirectory builds the port a termination reads products through. Without
// PRODUCT_INVENTORY_URL there is none (nil): the API then answers 501 to a termination, as the BFF
// leaves its product routes unregistered. With it, the service credential is required, because
// Product Inventory only answers a bearer token: AUTH_TOKEN_URL, PRODUCT_INVENTORY_CLIENT_ID (and
// _SECRET); the audience is AUTH_AUDIENCE, which the service validates as well.
func productDirectory(getEnv func(string) string) (ports.ProductDirectory, error) {
	base := getEnv("PRODUCT_INVENTORY_URL")
	if base == "" {
		return nil, nil
	}
	for _, k := range []string{"AUTH_TOKEN_URL", "PRODUCT_INVENTORY_CLIENT_ID"} {
		if getEnv(k) == "" {
			return nil, fmt.Errorf("%s is required when PRODUCT_INVENTORY_URL is set: Product Inventory only answers a bearer token", k)
		}
	}
	tokens := &apiauth.ClientCredentials{
		TokenURL: getEnv("AUTH_TOKEN_URL"), Audience: getEnv("AUTH_AUDIENCE"), Scope: productInventoryScope,
		ClientID: getEnv("PRODUCT_INVENTORY_CLIENT_ID"), ClientSecret: getEnv("PRODUCT_INVENTORY_CLIENT_SECRET"),
	}
	return productinventory.New(base, &http.Client{Timeout: productInventoryTimeout}, tokens), nil
}
