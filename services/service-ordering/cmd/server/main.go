// Command server runs the Service Ordering service: TMF641 service orders with their state machine,
// as REST and as the command from RabbitMQ that the order decomposition publishes (and the resolved
// fallout tickets of Assurance, which retry a failed order), with the probes
// on one port and the relay that publishes its transactional outbox.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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
	"tmf/services/service-ordering/internal/adapter/handler"
	"tmf/services/service-ordering/internal/adapter/publisher"
	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/adapter/worker"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

const (
	// connectionName is the name the service's connection shows in the broker's management UI.
	connectionName = "tmf-service-ordering"
	// publisherConnectionName is the name the relay's connection shows in the broker's management UI.
	publisherConnectionName = "tmf-service-ordering-publisher"
	// serviceExchange is the topic exchange the command arrives on and the events leave by, and
	// orderingQueue the queue bound to the command (scripts/rabbitmq/definitions.json).
	serviceExchange = "ex.domain.service"
	orderingQueue   = "q.service.ordering"
	// resourceExchange is where Resource Allocation takes its commands (cmd.resource.order.*) and
	// publishes its answers, and resourceAnswerQueue the queue this service consumes the answers
	// from (scripts/rabbitmq/definitions.json).
	resourceExchange    = "ex.domain.resource"
	resourceAnswerQueue = "q.service.ordering.resource"
	// resourceCommandPrefix is the routing key prefix of the commands sent to Resource Allocation.
	resourceCommandPrefix = "cmd.resource."
	// Service Activation takes cmd.service.activation.create on the service exchange and publishes
	// its results there; activationResultQueue is the queue this service consumes the results from
	// (scripts/rabbitmq/definitions.json).
	activationResultQueue = "q.service.ordering.activation"
	// activationCommandPrefix is the routing key prefix of the command sent to Service Activation.
	activationCommandPrefix = "cmd.service.activation."
	// orderExchange is where Order Management publishes evt.order.management.cancelled, and
	// cancelQueue the queue this service consumes it from (scripts/rabbitmq/definitions.json).
	orderExchange = "ex.domain.order"
	cancelQueue   = "q.service.ordering.cancel"
	// assuranceExchange is where Assurance publishes evt.troubleticket.resolved, and assuranceQueue
	// the queue this service consumes it from (scripts/rabbitmq/definitions.json): a resolved fallout
	// ticket with resolutionCode retry places a new service order for the failed one.
	assuranceExchange = "ex.domain.assurance"
	assuranceQueue    = "q.service.ordering.assurance"
	// customerExchange is where Customer Management publishes evt.customer.deleted, and
	// defaultErasureQueue the service's own durable queue for it (a queue per service, so one
	// service's failure never blocks another's erasure; docs/architecture/PERSONAL_DATA.md 4.3),
	// provisioned in scripts/rabbitmq/definitions.json; SERVICE_ORDERING_ERASURE_QUEUE overrides the name.
	customerExchange    = "customer.events"
	evtCustomerDeleted  = "evt.customer.deleted"
	defaultErasureQueue = "q.service-ordering.customer.erasure"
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
// SERVICE_ORDERING_OUTBOX_RETENTION says otherwise.
const defaultOutboxRetention = 7 * 24 * time.Hour

// defaultFulfilmentTimeout is how long an order may stay inProgress waiting for the answers of its
// resource orders, unless SERVICE_ORDERING_FULFILMENT_TIMEOUT says otherwise. The allocation's worst
// case is 83.5s for one contended delivery (3 re-attempts, services/resource-allocation/docs/
// ARCHITECTURE.md s.3), and a replica handles its up to 10 prefetched deliveries one at a time, so
// the last of them may wait about 14 minutes: 30 minutes is more than twice that, so a slow but
// healthy allocation is not failed (a late answer is released anyway, but the order would have
// failed for nothing). defaultFulfilmentInterval is how often the monitor looks.
const (
	defaultFulfilmentTimeout  = 30 * time.Minute
	defaultFulfilmentInterval = 30 * time.Second
)

// defaultInstallationTimeout is how long an order whose services are activated waits for its
// installation visit, unless SERVICE_ORDERING_INSTALLATION_TIMEOUT says otherwise. The wait is on a
// customer who books a technician slot and a visit that takes place: weeks, not minutes, so it is
// not the fulfilment timeout. 30 days is a default for the owner to confirm (task
// gap-025-installation-policy-owner), not a business rule.
const defaultInstallationTimeout = 30 * 24 * time.Hour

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
// pkg/apiauth: a service without them does not start), HTTP_PORT (default 8080), the fulfilment timeout
// (SERVICE_ORDERING_FULFILMENT_TIMEOUT, _INTERVAL), the installation visit (SERVICE_ORDERING_INSTALLATION_QUEUE:
// its consumer is off when unset, SERVICE_ORDERING_INSTALLATION_TIMEOUT) and the DB_* pool settings of pkg/dbpool.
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
	retention, err := envconfig.PositiveDuration("SERVICE_ORDERING_OUTBOX_RETENTION", getEnv("SERVICE_ORDERING_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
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

	fulfilmentTimeout, err := envconfig.PositiveDuration("SERVICE_ORDERING_FULFILMENT_TIMEOUT", getEnv("SERVICE_ORDERING_FULFILMENT_TIMEOUT"), defaultFulfilmentTimeout, "30m")
	if err != nil {
		return err
	}
	fulfilmentInterval, err := envconfig.PositiveDuration("SERVICE_ORDERING_FULFILMENT_INTERVAL", getEnv("SERVICE_ORDERING_FULFILMENT_INTERVAL"), defaultFulfilmentInterval, "30s")
	if err != nil {
		return err
	}
	allocate, err := resourceAllocationEnabled(getEnv("SERVICE_ORDERING_RESOURCE_ALLOCATION"))
	if err != nil {
		return err
	}
	// The erasure keys: without ERASURE_REF_KEY the service does not start, unless APP_ENV is one of
	// dev, development, test or local (pkg/erasure).
	erasureKeys, err := erasure.LoadConsumerKeys(getEnv)
	if err != nil {
		return err
	}
	erasureQueue := defaultErasureQueue
	if q := getEnv("SERVICE_ORDERING_ERASURE_QUEUE"); q != "" {
		erasureQueue = q
	}
	installationTimeout, err := envconfig.PositiveDuration("SERVICE_ORDERING_INSTALLATION_TIMEOUT", getEnv("SERVICE_ORDERING_INSTALLATION_TIMEOUT"), defaultInstallationTimeout, "720h")
	if err != nil {
		return err
	}
	// The installation consumer is opt-in: SERVICE_ORDERING_INSTALLATION_QUEUE names its queue
	// (q.service.ordering.installation, bound to ex.domain.order in scripts/rabbitmq/definitions.json),
	// unset it is off, so a rollout before the queue is provisioned (consumers declare passively) cannot
	// crash the pods. An order needing an installation (InstallationRequired) waits for the visit either way.
	installationQueue := getEnv("SERVICE_ORDERING_INSTALLATION_QUEUE")
	tm := repository.NewTransactionManager(db)
	erasureRepo := repository.NewErasureRepo(db, erasureKeys, retention)
	uc := usecase.New(repository.NewRepo(db), tm, publisher.NewOutboxPublisher(),
		usecase.WithResourceAllocation(allocate), usecase.WithErasureGuard(erasureRepo))
	events := handler.NewEvents(uc)
	eraser := usecase.NewEraseCustomer(erasureRepo, tm, erasureKeys, time.Now)

	// The consumer runs on the broker connection and dies with it: the supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, serviceExchange, orderingQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", orderingQueue, err)
		}
		if err := c.Subscribe(domain.CmdServiceOrderCreate, events.HandleCreate); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", orderingQueue, domain.CmdServiceOrderCreate, err)
		}
		answers, err := newConsumerFunc(conn, resourceExchange, resourceAnswerQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", resourceAnswerQueue, err)
		}
		for key, h := range map[string]rabbitmq.ConsumerHandler{
			domain.EvtResourceOrderCompleted: events.HandleResourceCompleted,
			domain.EvtResourceOrderFailed:    events.HandleResourceFailed,
		} {
			if err := answers.Subscribe(key, h); err != nil {
				_ = answers.Close()
				_ = c.Close()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", resourceAnswerQueue, key, err)
			}
		}
		results, err := newConsumerFunc(conn, serviceExchange, activationResultQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = answers.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", activationResultQueue, err)
		}
		for key, h := range map[string]rabbitmq.ConsumerHandler{
			domain.EvtServiceActivationCompleted: events.HandleActivationCompleted,
			domain.EvtServiceActivationFailed:    events.HandleActivationFailed,

			domain.EvtServiceDeactivationCompleted: events.HandleDeactivationCompleted,
			domain.EvtServiceDeactivationFailed:    events.HandleDeactivationFailed,
		} {
			if err := results.Subscribe(key, h); err != nil {
				_ = results.Close()
				_ = answers.Close()
				_ = c.Close()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", activationResultQueue, key, err)
			}
		}
		cancels, err := newConsumerFunc(conn, orderExchange, cancelQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = results.Close()
			_ = answers.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", cancelQueue, err)
		}
		if err := cancels.Subscribe(domain.EvtOrderManagementCancelled, events.HandleProductOrderCancelled); err != nil {
			_ = cancels.Close()
			_ = results.Close()
			_ = answers.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", cancelQueue, domain.EvtOrderManagementCancelled, err)
		}
		tickets, err := newConsumerFunc(conn, assuranceExchange, assuranceQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = cancels.Close()
			_ = results.Close()
			_ = answers.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", assuranceQueue, err)
		}
		if err := tickets.Subscribe(domain.EvtTroubleTicketResolved, events.HandleTicketResolved); err != nil {
			_ = tickets.Close()
			_ = cancels.Close()
			_ = results.Close()
			_ = answers.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", assuranceQueue, domain.EvtTroubleTicketResolved, err)
		}
		erasures, err := newConsumerFunc(conn, customerExchange, erasureQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = tickets.Close()
			_ = cancels.Close()
			_ = results.Close()
			_ = answers.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", erasureQueue, err)
		}
		// evt.customer.deleted: anonymise the customer's service orders, redact the audit rows, scrub
		// the outbox rows and queue the confirmation (PERSONAL_DATA.md 4).
		if err := erasures.Subscribe(evtCustomerDeleted, erasure.Handler(eraser.EraseCustomer)); err != nil {
			_ = erasures.Close()
			_ = tickets.Close()
			_ = cancels.Close()
			_ = results.Close()
			_ = answers.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", erasureQueue, evtCustomerDeleted, err)
		}
		var installs rabbitmq.Consumer
		if installationQueue != "" {
			installs, err = newConsumerFunc(conn, orderExchange, installationQueue, rabbitmq.WithMessageTimeout(30*time.Second))
			if err != nil {
				_ = erasures.Close()
				_ = tickets.Close()
				_ = cancels.Close()
				_ = results.Close()
				_ = answers.Close()
				_ = c.Close()
				return nil, fmt.Errorf("failed to create consumer %s: %w", installationQueue, err)
			}
			// The recorded installation visit of a product order: completes the service order that
			// waits for it, or is remembered for the one still activating.
			if err := installs.Subscribe(domain.EvtOrderManagementInstallationCompleted, events.HandleInstallationCompleted); err != nil {
				_ = installs.Close()
				_ = erasures.Close()
				_ = tickets.Close()
				_ = cancels.Close()
				_ = results.Close()
				_ = answers.Close()
				_ = c.Close()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", installationQueue, domain.EvtOrderManagementInstallationCompleted, err)
			}
		}
		return func() {
			if installs != nil {
				_ = installs.Close()
			}
			_ = erasures.Close()
			_ = tickets.Close()
			_ = cancels.Close()
			_ = results.Close()
			_ = answers.Close()
			_ = c.Close()
		}, nil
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
	// database, the broker connection and the consumers) are the only open paths; every other path,
	// the REST API under /tmf-api/ and an unknown one alike, is behind the token check (a 401 without
	// a valid token, so an unknown path is not a map of the API).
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
	outboxDone, prunerDone, monitorDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	outboxWorker := worker.NewOutboxWorker(db, pub, serviceExchange).WithRoute(resourceCommandPrefix, resourceExchange).
		WithRoute(activationCommandPrefix, serviceExchange)
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(ctx)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(ctx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()
	go func() {
		defer close(monitorDone)
		worker.NewFulfilmentMonitor(uc, fulfilmentTimeout, fulfilmentInterval).WithInstallationTimeout(installationTimeout).Run(ctx)
	}()
	defer func() { <-outboxDone; <-prunerDone; <-monitorDone }()

	slog.Info("Service Ordering Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}

// resourceAllocationEnabled reads SERVICE_ORDERING_RESOURCE_ALLOCATION: whether a new service order
// requests its resources from Resource Allocation (the default) or waits for REST to drive its
// states (false).
func resourceAllocationEnabled(value string) (bool, error) {
	if value == "" {
		return true, nil
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("SERVICE_ORDERING_RESOURCE_ALLOCATION must be true or false, got %q", value)
	}
	return enabled, nil
}
