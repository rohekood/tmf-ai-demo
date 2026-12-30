// Command server runs the Product Configurator (TMF C027) with its policy repository (a TMF644
// style subset): it validates a bundle configuration against compatibility and dependency
// rules kept as policies in PostgreSQL, reading the offerings from the product catalog over
// RabbitMQ request-reply. The service declares no queue and publishes no event.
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

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/product-configurator/internal/adapter/handler"
	"tmf/services/product-configurator/internal/adapter/repository"
	"tmf/services/product-configurator/internal/adapter/rpc"
	"tmf/services/product-configurator/internal/usecase"
)

// connectionName is the label the broker UI lists the RPC connection under.
const connectionName = "tmf-product-configurator-rpc"

const defaultRabbitURL = "amqp://guest:guest@localhost:5672/"

// rpcClient is what run needs from the RPC client.
type rpcClient interface {
	rpc.Requester
	Connection() *amqp.Connection
	Close() error
}

// Seams for tests: the process exit, the RPC client, the HTTP bind and the clock.
var (
	exit         = os.Exit
	newRPCClient = func(url string) (rpcClient, error) {
		c, err := rabbitmq.NewRPCClient(url, rabbitmq.WithConnectionName(connectionName))
		if err != nil {
			return nil, err
		}
		return c, nil
	}
	listen = health.Listen
	now    = time.Now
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

// run wires the service and blocks until ctx is cancelled. Configuration: DB_URL (required, the
// policy store; the DB_* pool variables apply), RABBITMQ_URL (the broker the catalog queries go
// through) and HTTP_PORT (default 8080).
func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return errors.New("DB_URL environment variable is required")
	}
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = defaultRabbitURL
	}
	// The port must be an integer in 1-65535: 0 would let the kernel pick a port nothing can
	// reach. Tests that need a kernel-assigned port rewrite the address in the listen seam.
	port, err := httpport.Resolve(getEnv("HTTP_PORT"), defaultPort)
	if err != nil {
		return err
	}

	db, err := gormpool.Open(gormPostgres.Open(dbURL), getEnv)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	// DB() cannot fail for the postgres driver's *sql.DB pool.
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()

	m, err := migrate.New("file://internal/infrastructure/postgres/migrations", dbURL)
	if err != nil {
		return fmt.Errorf("failed to initialize migrations: %w", err)
	}
	defer func() { _, _ = m.Close() }()
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("failed to run migrations: %w", err)
	}
	slog.Info("database migrations applied successfully")

	client, err := newRPCClient(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}
	defer func() { _ = client.Close() }()

	repo := repository.NewRepository(db)
	catalog := rpc.NewCatalog(client, now)
	policies := usecase.NewPolicies(repo, catalog, uuid.NewString, now)
	configurator := usecase.NewConfigurator(repo, catalog)

	// One HTTP server: the REST APIs and the probes (/healthz is liveness; /readyz and /health
	// report the database and the broker connection the catalog reads need).
	mux := http.NewServeMux()
	handler.NewHTTP(policies, configurator).Register(mux)
	probes := health.New(sqlDB.PingContext, client.Connection).Handler()
	for _, p := range []string{"GET /healthz", "GET /readyz", "GET /health"} {
		mux.Handle(p, probes)
	}
	srv, err := listen(":"+port, mux)
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	slog.Info("Product Configurator Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
