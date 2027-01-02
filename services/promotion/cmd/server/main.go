// Command server runs the Promotion service: the TMF671 Promotion REST API over PostgreSQL, with
// the probe endpoints on the same port. The campaign events (evt.campaign.*) are published by the
// outbox relay that promotion-campaign-event-producer adds; this binary does not talk to RabbitMQ yet.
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

	gormPostgres "gorm.io/driver/postgres"

	"tmf/pkg/apiauth"
	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/httpport"
	"tmf/services/promotion/internal/adapter/handler"
	"tmf/services/promotion/internal/adapter/health"
	"tmf/services/promotion/internal/adapter/httpserver"
	"tmf/services/promotion/internal/adapter/repository"
	"tmf/services/promotion/internal/usecase"
)

// Seams for tests: the process exit, the migration run and the listener, so run's failure paths
// can be reached without breaking a live database and the port can be kernel-assigned.
var (
	exit    = os.Exit
	migrate = repository.Migrate
	listen  = httpserver.Listen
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
// DB_URL, AUTH_ISSUER_URL and AUTH_AUDIENCE (both or neither; neither makes the API answer 503), HTTP_PORT (default 8080) and the DB_*
// pool settings of pkg/dbpool.
func run(ctx context.Context, getEnv func(string) string) error {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return errors.New("DB_URL environment variable is required")
	}
	// The REST API accepts only the tokens of the configured issuer and audience. With neither
	// set the API answers 503 (never open); with only one set the service does not start. Checked
	// before the database is opened.
	authn, err := apiAuth(getEnv)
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

	uc := usecase.NewPromotionUseCase(repository.NewPromotionRepo(db), repository.NewTransactionManager(db))

	// One mux: the probes are the only open paths; every other path, unknown ones included, is
	// behind the token check.
	mux := http.NewServeMux()
	handler.New(uc, authn).Register(mux)
	health.New(sqlDB.PingContext).Register(mux)

	srv, err := listen(":"+port, handler.Middleware(mux, slog.Default()))
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	slog.Info("Promotion Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}

// apiAuth builds the authenticator of the REST API from AUTH_ISSUER_URL and AUTH_AUDIENCE
// (pkg/apiauth). With neither set it returns nil, which mounts the API as a 503.
func apiAuth(getEnv func(string) string) (apiauth.Authenticator, error) {
	if getEnv(apiauth.EnvIssuerURL) == "" && getEnv(apiauth.EnvAudience) == "" {
		slog.Warn("AUTH_ISSUER_URL and AUTH_AUDIENCE are not set: the promotion API answers 503")
		return nil, nil
	}
	return apiauth.FromEnv(getEnv)
}
