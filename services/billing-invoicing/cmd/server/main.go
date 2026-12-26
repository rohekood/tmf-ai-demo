// Command server runs the Billing and Invoicing service: the bill run that turns the charges
// Rating recorded on a billing account into a TMF678 CustomerBill, and the read API of the bills,
// with the probes on one port.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	gormPostgres "gorm.io/driver/postgres"

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/services/billing-invoicing/internal/adapter/handler"
	"tmf/services/billing-invoicing/internal/adapter/ratingclient"
	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/usecase"
)

// ratingTimeout bounds each request to Rating.
const ratingTimeout = 15 * time.Second

// Seams for tests: the process exit, the migration run and the HTTP bind, so run's failure paths
// can be reached without breaking a live dependency and the port can be kernel-assigned.
var (
	exit    = os.Exit
	migrate = repository.Migrate
	listen  = health.Listen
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
// DB_URL and RATING_URL (the base URL of the Rating service; both required), HTTP_PORT (default
// 8080) and the DB_* pool settings of pkg/dbpool. The service uses no message broker.
func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return errors.New("DB_URL environment variable is required")
	}
	ratingURL := getEnv("RATING_URL")
	if ratingURL == "" {
		return errors.New("RATING_URL environment variable is required")
	}
	if u, err := url.Parse(ratingURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("RATING_URL must be an http(s) URL")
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

	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), ratingclient.New(ratingURL, ratingTimeout))

	// One HTTP server: the API under /tmf-api/, the probes everywhere else.
	root := http.NewServeMux()
	api := http.NewServeMux()
	handler.NewREST(uc).Register(api)
	root.Handle("/tmf-api/", api)
	root.Handle("/", handler.Probes(sqlDB.PingContext))
	srv, err := listen(":"+port, handler.Middleware(root, logger))
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	slog.Info("Billing Invoicing Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
