package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"tmf/services/pocv/internal/app"
)

// Seams for tests: the process exit and the service runner.
var (
	osExit = os.Exit
	runApp = app.Run
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, os.Getenv, logger)
	stop()
	if err != nil {
		osExit(1)
	}
}

// run builds the configuration from the environment and runs the service until
// ctx is cancelled.
func run(ctx context.Context, getenv func(string) string, logger *slog.Logger) error {
	logger.Info("Starting POCV Service...")

	cfg := app.DefaultConfig()
	if v := getenv("DATABASE_URL"); v != "" {
		cfg.DatabaseURL = v
	}
	if v := getenv("RABBITMQ_URL"); v != "" {
		cfg.RabbitMQURL = v
	}

	if err := runApp(ctx, cfg); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}
	logger.Info("POCV Service Stopped.")
	return nil
}
