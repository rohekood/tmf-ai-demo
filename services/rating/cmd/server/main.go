// Command server runs the Rating service: it rates the items of every completed order, recurring
// and one-time, into charge records on the customer's billing account (TMF678
// appliedCustomerBillingRate), and rates the usage records a usage source posts (TMF635, priced by
// Pricing), with the API and the probes on one port.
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
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/rating/internal/adapter/handler"
	"tmf/services/rating/internal/adapter/pricing"
	"tmf/services/rating/internal/adapter/repository"
	"tmf/services/rating/internal/core/ports"
	"tmf/services/rating/internal/usecase"
)

const (
	// connectionName is the name the service's connection shows in the broker's management UI.
	connectionName = "tmf-rating"
	// orderExchange is the exchange Order Management publishes its events to, and ratingQueue the
	// queue bound to its completed event (scripts/rabbitmq/definitions.json).
	orderExchange = "ex.domain.order"
	ratingQueue   = "q.rating"
	// pricingScope is the scope of the token Rating presents to Pricing to price usage.
	pricingScope = "usage:price"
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
// DB_URL and RABBITMQ_URL (both required), AUTH_ISSUER_URL and AUTH_AUDIENCE (both required, see
// pkg/apiauth: a service without them does not start), HTTP_PORT (default 8080) and the DB_* pool settings of
// pkg/dbpool.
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

	pricer, err := usagePricer(getEnv)
	if err != nil {
		return err
	}
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), pricer)
	events := handler.NewEvents(uc)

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

	slog.Info("Rating Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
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
