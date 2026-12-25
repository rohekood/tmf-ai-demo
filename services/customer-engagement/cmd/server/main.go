// Command server runs the Customer Engagement service: order notifications (TMF681 Communication
// Management, a log channel in the first slice) and loyalty points (TMF658 Loyalty Management),
// both caused by Order Management's events, with their read APIs and the probes on one port.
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

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/customer-engagement/internal/adapter/channel"
	"tmf/services/customer-engagement/internal/adapter/handler"
	"tmf/services/customer-engagement/internal/adapter/repository"
	"tmf/services/customer-engagement/internal/usecase"
)

const (
	// connectionName is the name the service's connection shows in the broker's management UI.
	connectionName = "tmf-customer-engagement"
	// orderExchange is the exchange Order Management publishes its events to, and engagementQueue
	// the queue bound to its created, completed, held, cancelled and reviewed events (scripts/rabbitmq/definitions.json).
	orderExchange   = "ex.domain.order"
	engagementQueue = "q.customer.engagement"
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
// DB_URL and RABBITMQ_URL (both required), HTTP_PORT (default 8080) and the DB_* pool settings of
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

	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), channel.NewLog(logger))
	events := handler.NewEvents(uc)

	// The consumer runs on the broker connection and dies with it: the supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, orderExchange, engagementQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", engagementQueue, err)
		}
		for _, sub := range []struct {
			key string
			h   rabbitmq.ConsumerHandler
		}{
			{rabbitmq.EvtOrderManagementCreated, events.HandleOrderCreated},
			{rabbitmq.EvtOrderManagementCompleted, events.HandleOrderCompleted},
			{rabbitmq.EvtOrderManagementHeld, events.HandleOrderHeld},
			{rabbitmq.EvtOrderManagementCancelled, events.HandleOrderCancelled},
			{rabbitmq.EvtOrderManagementReviewed, events.HandleOrderReviewed},
		} {
			if err := c.Subscribe(sub.key, sub.h); err != nil {
				_ = c.Close()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", engagementQueue, sub.key, err)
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

	// One HTTP server: the read APIs under /tmf-api/, the probes everywhere else (/healthz is
	// liveness, /readyz and /health report the database, the broker connection and the consumer).
	root := http.NewServeMux()
	api := http.NewServeMux()
	handler.NewREST(uc).Register(api)
	root.Handle("/tmf-api/", api)
	root.Handle("/", health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler())
	srv, err := listen(":"+port, handler.Middleware(root, logger))
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	slog.Info("Customer Engagement Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
