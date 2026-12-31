package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"tmf/pkg/dbpool"
	"tmf/pkg/envconfig"
	"tmf/pkg/httpport"
	"tmf/services/pocv/internal/app"
	"tmf/services/pocv/internal/usecase"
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
	port, perr := httpport.Resolve(getenv("HTTP_PORT"), cfg.HealthPort)
	if perr != nil {
		logger.Error("POCV Service failed", "error", perr)
		return perr
	}
	cfg.HealthPort = port

	// SAGA_TIMEOUT / SAGA_TIMEOUT_INTERVAL are Go durations ("5m", "30s"); an
	// invalid or non-positive value is rejected at startup rather than ignored.
	var err error
	if cfg.SagaTimeout, err = envconfig.PositiveDuration("SAGA_TIMEOUT", getenv("SAGA_TIMEOUT"), cfg.SagaTimeout, "5m"); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}
	if cfg.TimeoutInterval, err = envconfig.PositiveDuration("SAGA_TIMEOUT_INTERVAL", getenv("SAGA_TIMEOUT_INTERVAL"), cfg.TimeoutInterval, "30s"); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}

	if cfg.OutboxRetention, err = envconfig.PositiveDuration("POCV_OUTBOX_RETENTION", getenv("POCV_OUTBOX_RETENTION"), cfg.OutboxRetention, "168h"); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}

	if cfg.CompensationMaxAttempts, err = envconfig.IntAtLeast("SAGA_COMPENSATION_MAX_ATTEMPTS", getenv("SAGA_COMPENSATION_MAX_ATTEMPTS"), cfg.CompensationMaxAttempts, 1); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}

	if cfg.ReviewSLA, err = reviewSLAFromEnv(getenv, cfg.ReviewSLA); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}

	if cfg.DBPool, err = dbpool.ConfigFromEnv(getenv); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}

	if err := runApp(ctx, cfg); err != nil {
		logger.Error("POCV Service failed", "error", err)
		return err
	}
	logger.Info("POCV Service Stopped.")
	return nil
}

// reviewSLAFromEnv reads the review SLA of held credit-referral orders (every variable is
// optional; an invalid value is rejected at startup rather than ignored):
//
//	CREDIT_REVIEW_REMINDER_AFTER  working time before the operator is reminded (default 4h)
//	CREDIT_REVIEW_EXPIRE_AFTER    wall-clock time before the order is rejected as expired (default 72h)
//	CREDIT_REVIEW_TIMEZONE        IANA time zone of the working hours (default Europe/Amsterdam)
//	CREDIT_REVIEW_WORKDAY_START   HH:MM, Monday to Friday (default 09:00)
//	CREDIT_REVIEW_WORKDAY_END     HH:MM (default 17:00)
func reviewSLAFromEnv(getenv func(string) string, def usecase.ReviewSLA) (usecase.ReviewSLA, error) {
	reminder, err := envconfig.PositiveDuration("CREDIT_REVIEW_REMINDER_AFTER", getenv("CREDIT_REVIEW_REMINDER_AFTER"), def.ReminderAfter, "4h")
	if err != nil {
		return def, err
	}
	expire, err := envconfig.PositiveDuration("CREDIT_REVIEW_EXPIRE_AFTER", getenv("CREDIT_REVIEW_EXPIRE_AFTER"), def.ExpireAfter, "72h")
	if err != nil {
		return def, err
	}
	return usecase.NewReviewSLA(reminder, expire,
		valueOr(getenv("CREDIT_REVIEW_TIMEZONE"), usecase.DefaultReviewTimezone),
		valueOr(getenv("CREDIT_REVIEW_WORKDAY_START"), usecase.DefaultWorkdayStart),
		valueOr(getenv("CREDIT_REVIEW_WORKDAY_END"), usecase.DefaultWorkdayEnd))
}

// valueOr is v, or def when v is empty.
func valueOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
