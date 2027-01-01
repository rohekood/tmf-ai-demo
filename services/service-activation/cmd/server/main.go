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
	"strconv"
	"strings"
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
	"tmf/services/service-activation/internal/core/ports"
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
	// messageTimeout bounds the handling of one command; the network calls must fit inside it.
	messageTimeout = 30 * time.Second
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

// Defaults of the retry budget and of the resumer that enforces it (see run).
const (
	defaultRetryBudget    = 6 * time.Hour
	defaultResumeInterval = time.Minute
	defaultResumeAfter    = 2 * time.Minute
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
	retryBudget, err := envconfig.PositiveDuration("SERVICE_ACTIVATION_RETRY_BUDGET", getEnv("SERVICE_ACTIVATION_RETRY_BUDGET"), defaultRetryBudget, "6h")
	if err != nil {
		return err
	}
	resumeInterval, err := envconfig.PositiveDuration("SERVICE_ACTIVATION_RESUME_INTERVAL", getEnv("SERVICE_ACTIVATION_RESUME_INTERVAL"), defaultResumeInterval, "1m")
	if err != nil {
		return err
	}
	resumeAfter, err := envconfig.PositiveDuration("SERVICE_ACTIVATION_RESUME_AFTER", getEnv("SERVICE_ACTIVATION_RESUME_AFTER"), defaultResumeAfter, "2m")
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

	network, tester, err := newNetwork(getEnv)
	if err != nil {
		return err
	}
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(), network, tester).
		WithRetryBudget(retryBudget)
	events := handler.NewEvents(uc)

	// The consumer runs on the broker connection and dies with it: the supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, serviceExchange, activationQueue, rabbitmq.WithMessageTimeout(messageTimeout))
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
	outboxDone, prunerDone, resumerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	outboxWorker := worker.NewOutboxWorker(db, pub, serviceExchange)
	go func() {
		defer close(outboxDone)
		outboxWorker.Start(ctx)
	}()
	go func() {
		defer close(prunerDone)
		runOutboxPruner(ctx, outbox.NewPruner(outboxWorker, retention, outboxPruneInterval))
	}()
	go func() {
		defer close(resumerDone)
		worker.RunResumer(ctx, uc, resumeInterval, resumeAfter)
	}()
	defer func() { <-outboxDone; <-prunerDone; <-resumerDone }()

	slog.Info("Service Activation Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}

// checkMockAllowed refuses the mock NMS with APP_ENV=production (or prod, case-insensitive): it
// configures nothing on a real network, so a production deployment running it would report every
// activation as done while nothing changed. The same rule as the stand-in network inventory of the
// resource-allocation service: SERVICE_ACTIVATION_ALLOW_MOCK_NMS=true says the mock is intended (a
// pilot before a real NMS exists) and a warning is logged then. The failure hooks
// (SERVICE_ACTIVATION_MOCK_FAIL_*) are test hooks and are refused in production even when the mock
// is allowed. Configure SERVICE_ACTIVATION_NMS_URL for a real network.
func checkMockAllowed(getEnv func(string) string) error {
	switch strings.ToLower(strings.TrimSpace(getEnv("APP_ENV"))) {
	case "production", "prod":
	default:
		return nil
	}
	for _, hook := range []string{"SERVICE_ACTIVATION_MOCK_FAIL_APPLY", "SERVICE_ACTIVATION_MOCK_FAIL_TEST", "SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK"} {
		if getEnv(hook) != "" {
			return fmt.Errorf("%s is refused with APP_ENV=production: the mock NMS failure hooks are for tests and staging", hook)
		}
	}
	raw := strings.TrimSpace(getEnv("SERVICE_ACTIVATION_ALLOW_MOCK_NMS"))
	allowed := false
	if raw != "" {
		var err error
		if allowed, err = strconv.ParseBool(raw); err != nil {
			return fmt.Errorf("SERVICE_ACTIVATION_ALLOW_MOCK_NMS must be true or false, got %q", raw)
		}
	}
	if !allowed {
		return errors.New("the mock NMS, a test double that configures nothing on a real network, is refused with APP_ENV=production " +
			"(set SERVICE_ACTIVATION_NMS_URL for a real network, or SERVICE_ACTIVATION_ALLOW_MOCK_NMS=true to run the mock knowingly)")
	}
	slog.Warn("running the mock NMS in production: activations are recorded but nothing is configured on a network")
	return nil
}

// newNetwork returns the network and service test adapters: the HTTP adapter when
// SERVICE_ACTIVATION_NMS_URL is set, else the mock. The HTTP adapter reads its configuration
// templates from the JSON file SERVICE_ACTIVATION_NMS_TEMPLATES_FILE (required), authenticates with
// SERVICE_ACTIVATION_NMS_TOKEN if set, and takes the per-call deadlines
// SERVICE_ACTIVATION_NMS_APPLY_TIMEOUT (10s), _TEST_TIMEOUT (10s) and _ROLLBACK_TIMEOUT (8s), which
// together must fit the message timeout, and SERVICE_ACTIVATION_NMS_ATTEMPTS (3) tries per call.
func newNetwork(getEnv func(string) string) (ports.Network, ports.ServiceTester, error) {
	nmsURL := getEnv("SERVICE_ACTIVATION_NMS_URL")
	if nmsURL == "" {
		if err := checkMockAllowed(getEnv); err != nil {
			return nil, nil, err
		}
		mock := nms.NewMock(getEnv("SERVICE_ACTIVATION_MOCK_FAIL_APPLY"), getEnv("SERVICE_ACTIVATION_MOCK_FAIL_TEST")).
			RefusingRollbackOf(getEnv("SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK"))
		slog.Warn("using the mock NMS: no network is configured (SERVICE_ACTIVATION_NMS_URL is unset)",
			"failApply", getEnv("SERVICE_ACTIVATION_MOCK_FAIL_APPLY"), "failTest", getEnv("SERVICE_ACTIVATION_MOCK_FAIL_TEST"),
			"failRollback", getEnv("SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK"))
		return mock, mock, nil
	}
	cfg := nms.HTTPConfig{BaseURL: nmsURL, Token: getEnv("SERVICE_ACTIVATION_NMS_TOKEN"), Backoff: 200 * time.Millisecond}
	file := getEnv("SERVICE_ACTIVATION_NMS_TEMPLATES_FILE")
	if file == "" {
		return nil, nil, errors.New("SERVICE_ACTIVATION_NMS_TEMPLATES_FILE environment variable is required with SERVICE_ACTIVATION_NMS_URL")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read the NMS templates: %w", err)
	}
	if cfg.Templates, err = nms.ParseTemplates(data); err != nil {
		return nil, nil, err
	}
	for _, t := range []struct {
		name, def string
		into      *time.Duration
		value     time.Duration
	}{
		{"SERVICE_ACTIVATION_NMS_APPLY_TIMEOUT", "10s", &cfg.ApplyTimeout, 10 * time.Second},
		{"SERVICE_ACTIVATION_NMS_TEST_TIMEOUT", "10s", &cfg.TestTimeout, 10 * time.Second},
		{"SERVICE_ACTIVATION_NMS_ROLLBACK_TIMEOUT", "8s", &cfg.RollbackTimeout, 8 * time.Second},
	} {
		if *t.into, err = envconfig.PositiveDuration(t.name, getEnv(t.name), t.value, t.def); err != nil {
			return nil, nil, err
		}
	}
	if total := cfg.ApplyTimeout + cfg.TestTimeout + cfg.RollbackTimeout; total > messageTimeout {
		return nil, nil, fmt.Errorf("the NMS timeouts add up to %s, more than the %s a command may take", total, messageTimeout)
	}
	if cfg.Attempts, err = envconfig.IntAtLeast("SERVICE_ACTIVATION_NMS_ATTEMPTS", getEnv("SERVICE_ACTIVATION_NMS_ATTEMPTS"), 3, 1); err != nil {
		return nil, nil, err
	}
	h, err := nms.NewHTTP(cfg)
	if err != nil {
		return nil, nil, err
	}
	slog.Info("using the HTTP NMS adapter", "templates", len(cfg.Templates), "attempts", cfg.Attempts,
		"applyTimeout", cfg.ApplyTimeout, "testTimeout", cfg.TestTimeout, "rollbackTimeout", cfg.RollbackTimeout)
	return h, h, nil
}
