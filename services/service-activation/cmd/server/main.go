// Command server runs the Service Activation service: it consumes the command to activate an RFS
// item of a service order, configures it on the network (a mock NMS in this slice), runs the
// post-activation service test and publishes the result through the transactional outbox. A
// read-only API (TMF640 monitor, TMF653 service test) and the probes share one port.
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
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-activation/internal/adapter/handler"
	"tmf/services/service-activation/internal/adapter/nms"
	"tmf/services/service-activation/internal/adapter/publisher"
	"tmf/services/service-activation/internal/adapter/repository"
	"tmf/services/service-activation/internal/adapter/worker"
	"tmf/services/service-activation/internal/core/domain"
	"tmf/services/service-activation/internal/usecase"
)

const (
	// connectionName is the name the service's connection shows in the broker's management UI.
	connectionName = "tmf-service-activation"
	// publisherConnectionName is the name the relay's connection shows in the broker's management UI.
	publisherConnectionName = "tmf-service-activation-publisher"
	// serviceExchange is the topic exchange the command arrives on and the result events leave by,
	// and activationQueue the queue bound to the command (scripts/rabbitmq/definitions.json).
	serviceExchange = "ex.domain.service"
	activationQueue = "q.service.activation"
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
// SERVICE_ACTIVATION_OUTBOX_RETENTION says otherwise.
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
// DB_URL and RABBITMQ_URL (both required) with AUTH_ISSUER_URL and AUTH_AUDIENCE (pkg/apiauth), HTTP_PORT (default 8080), the mock NMS's failures
// (SERVICE_ACTIVATION_MOCK_FAIL_APPLY, SERVICE_ACTIVATION_MOCK_FAIL_TEST), the outbox retention
// and the DB_* pool settings of pkg/dbpool.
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
	// The read API accepts only the tokens of the configured issuer and audience: without them the
	// service does not start, so it can never serve its API unauthenticated. Checked before the
	// database is opened.
	authn, err := apiauth.FromEnv(getEnv)
	if err != nil {
		return err
	}
	retention, err := envconfig.PositiveDuration("SERVICE_ACTIVATION_OUTBOX_RETENTION", getEnv("SERVICE_ACTIVATION_OUTBOX_RETENTION"), defaultOutboxRetention, "168h")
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
	// connection loss; the results wait in outbox_events meanwhile.
	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	// The only network adapter of the first slice is the mock: deterministic, with configurable
	// failures for tests and smoke runs.
	mock := nms.NewMock(getEnv("SERVICE_ACTIVATION_MOCK_FAIL_APPLY"), getEnv("SERVICE_ACTIVATION_MOCK_FAIL_TEST")).
		RefusingRollbackOf(getEnv("SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK"))
	slog.Warn("using the mock NMS: no network is configured",
		"failApply", getEnv("SERVICE_ACTIVATION_MOCK_FAIL_APPLY"), "failTest", getEnv("SERVICE_ACTIVATION_MOCK_FAIL_TEST"),
		"failRollback", getEnv("SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK"))
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(), mock, mock)
	events := handler.NewEvents(uc)

	// The consumer runs on the broker connection and dies with it: the supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, serviceExchange, activationQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", activationQueue, err)
		}
		for _, sub := range []struct {
			key    string
			handle rabbitmq.ConsumerHandler
		}{
			{domain.CmdServiceActivationCreate, events.HandleCreate},
			{domain.CmdServiceDeactivationCreate, events.HandleDeactivate},
		} {
			if err := c.Subscribe(sub.key, sub.handle); err != nil {
				_ = c.Close()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", activationQueue, sub.key, err)
			}
		}
		return func() { _ = c.Close() }, nil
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

	// One HTTP server: the read API under /tmf-api/ and the probes. Every path but the exact GET
	// probes (/healthz is liveness, /readyz and /health report the database, the broker connection
	// and the consumer), the read API and an unknown one alike, is behind the token check (a 401
	// without a valid token, so an unknown path is not a map of the API).
	mux := http.NewServeMux()
	handler.NewREST(uc, authn).Register(mux)
	probeHandler := health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler()
	for _, p := range []string{"GET /healthz", "GET /readyz", "GET /health"} {
		mux.Handle(p, probeHandler)
	}
	srv, err := listen(":"+port, handler.Middleware(mux, logger))
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	// Run waits for the relay before returning, so no tick is left running against the pool or the
	// publisher closed by the defers above (deferred last, run first).
	outboxDone, prunerDone := make(chan struct{}), make(chan struct{})
	outboxWorker := worker.NewOutboxWorker(db, pub, serviceExchange)
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(ctx)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(ctx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()
	defer func() { <-outboxDone; <-prunerDone }()

	slog.Info("Service Activation Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
