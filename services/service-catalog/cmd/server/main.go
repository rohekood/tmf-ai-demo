// Command server runs the Service Catalog Management service: the TMF633 ServiceSpecification
// REST API over PostgreSQL, with the probe endpoints on the same port.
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

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/httpport"
	"tmf/services/service-catalog/internal/adapter/handler"
	"tmf/services/service-catalog/internal/adapter/health"
	"tmf/services/service-catalog/internal/adapter/httpserver"
	"tmf/services/service-catalog/internal/adapter/repository"
	"tmf/services/service-catalog/internal/usecase"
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
// DB_URL (required), HTTP_PORT (default 8080) and the DB_* pool settings of pkg/dbpool.
func run(ctx context.Context, getEnv func(string) string) error {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return errors.New("DB_URL environment variable is required")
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

	repo := repository.NewSpecificationRepo(db)
	uc := usecase.NewSpecificationUseCase(repo, repository.NewTransactionManager(db))

	mux := http.NewServeMux()
	handler.New(uc).Register(mux)
	health.New(sqlDB.PingContext).Register(mux)

	srv, err := listen(":"+port, handler.Middleware(mux, slog.Default()))
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	slog.Info("Service Catalog Management Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}
