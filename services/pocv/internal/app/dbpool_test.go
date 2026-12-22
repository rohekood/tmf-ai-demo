package app_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"tmf/pkg/dbpool"
	"tmf/services/pocv/internal/app"
)

// runForPool runs the service against a real Postgres and an unreachable broker (so Run returns
// right after the pool is configured) and returns the pool config Run applied.
func runForPool(t *testing.T, pool dbpool.Config) dbpool.Config {
	t.Helper()
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		t.Skip("no postgres")
	}
	var applied dbpool.Config
	var appliedTo *sql.DB
	restore := app.SetApplyPool(func(db *sql.DB, cfg dbpool.Config) {
		applied, appliedTo = cfg, db
		dbpool.Apply(db, cfg)
	})
	defer restore()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := app.Config{
		DatabaseURL: pgConnStr,
		RabbitMQURL: "amqp://bad:bad@127.0.0.1:65503/",
		Exchange:    "ex.domain.order",
		QueueName:   "q.pocv.saga.test",
		DBPool:      pool,
	}
	if err := app.Run(ctx, cfg); err == nil {
		t.Fatal("expected the unreachable broker to fail Run")
	}
	if appliedTo == nil {
		t.Fatal("Run did not apply pool limits to the database")
	}
	if got := appliedTo.Stats().MaxOpenConnections; got != applied.MaxOpenConns {
		t.Fatalf("MaxOpenConnections = %d, want %d", got, applied.MaxOpenConns)
	}
	return applied
}

func TestRun_AppliesConfiguredPoolLimits(t *testing.T) {
	want := dbpool.Config{MaxOpenConns: 7, MaxIdleConns: 3, ConnMaxLifetime: time.Minute, ConnMaxIdleTime: time.Second}
	if got := runForPool(t, want); got != want {
		t.Fatalf("applied %+v, want %+v", got, want)
	}
}

func TestRun_ZeroPoolConfigUsesDefaultsNotUnbounded(t *testing.T) {
	if got := runForPool(t, dbpool.Config{}); got != dbpool.DefaultConfig() {
		t.Fatalf("applied %+v, want defaults", got)
	}
}
