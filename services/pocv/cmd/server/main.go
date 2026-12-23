package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"tmf/pkg/dbpool"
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

	// HTTP_PORT unset or empty keeps the default; the port must be an integer in 1-65535: 0 would
	// let the kernel pick a port nothing can probe, and a non-numeric value only fails at bind time.
	if v := getenv("HTTP_PORT"); v != "" {
		cfg.HealthPort = v
	}
	if n, perr := strconv.Atoi(cfg.HealthPort); perr != nil || n < 1 || n > 65535 {
		err := fmt.Errorf("invalid HTTP_PORT %q: must be an integer from 1 to 65535", cfg.HealthPort)
		logger.Error("POCV Service failed", "error", err)
		return err
	}

	// SAGA_TIMEOUT / SAGA_TIMEOUT_INTERVAL are Go durations ("5m", "30s"); an
	// invalid or non-positive value is rejected at startup rather than ignored.
	var err error
	if cfg.SagaTimeout, err = durationEnv(getenv, "SAGA_TIMEOUT", cfg.SagaTimeout); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}
	if cfg.TimeoutInterval, err = durationEnv(getenv, "SAGA_TIMEOUT_INTERVAL", cfg.TimeoutInterval); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}

	if cfg.CompensationMaxAttempts, err = intEnv(getenv, "SAGA_COMPENSATION_MAX_ATTEMPTS", cfg.CompensationMaxAttempts); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}

	cfg.DBPool = dbpool.ConfigFromEnv(getenv)

	if err := runApp(ctx, cfg); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}
	logger.Info("POCV Service Stopped.")
	return nil
}

// intEnv reads a positive integer from the environment, def when unset.
func intEnv(getenv func(string) string, name string, def int) (int, error) {
	v := getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s=%q: want a positive integer such as 3", name, v)
	}
	return n, nil
}

// durationEnv reads a positive Go duration from the environment, def when unset.
func durationEnv(getenv func(string) string, name string, def time.Duration) (time.Duration, error) {
	v := getenv(name)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s=%q: want a positive duration such as 5m", name, v)
	}
	return d, nil
}
