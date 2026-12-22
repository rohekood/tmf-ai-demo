package app_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"tmf/pkg/dbpool"
	"tmf/services/pocv/internal/app"

	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// runForPool runs the service against a real Postgres and an unreachable broker (so Run returns
// right after the pool is configured) and returns the pool config Run applied.
func runForPool(t *testing.T, pool dbpool.Config) (dbpool.Config, int) {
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
	return applied, appliedTo.Stats().MaxOpenConnections
}

func TestRun_AppliesConfiguredPoolLimits(t *testing.T) {
	want := dbpool.Config{MaxOpenConns: 7, MaxIdleConns: 3, ConnMaxLifetime: time.Minute, ConnMaxIdleTime: time.Second}
	got, open := runForPool(t, want)
	if got != want || open != 7 {
		t.Fatalf("applied %+v (open %d), want %+v (open 7)", got, open, want)
	}
}

func TestRun_ZeroPoolConfigUsesDefaultsNotUnbounded(t *testing.T) {
	got, open := runForPool(t, dbpool.Config{})
	if got != dbpool.DefaultConfig() || open != dbpool.DefaultConfig().MaxOpenConns {
		t.Fatalf("applied %+v (open %d), want defaults", got, open)
	}
}

// A programmatic pool below the minimum gets the same treatment as the environment path:
// the default, never a pool the outbox relay could starve.
func TestRun_PoolBelowMinimumFallsBackToDefault(t *testing.T) {
	_, open := runForPool(t, dbpool.Config{MaxOpenConns: 1, MaxIdleConns: 1})
	if open != dbpool.DefaultConfig().MaxOpenConns {
		t.Fatalf("MaxOpenConnections = %d, want the default %d", open, dbpool.DefaultConfig().MaxOpenConns)
	}
}

func TestOpenDB_FailsWhenPoolCannotBeBounded(t *testing.T) {
	dialector := gormPostgres.New(gormPostgres.Config{Conn: notSQLPool{}})
	db, sqlDB, err := app.OpenDB(dialector, dbpool.DefaultConfig())
	if !errors.Is(err, gorm.ErrInvalidDB) {
		t.Fatalf("OpenDB error = %v, want gorm.ErrInvalidDB", err)
	}
	if db != nil || sqlDB != nil {
		t.Fatal("OpenDB must not return a handle whose pool is unbounded")
	}
}

func TestOpenDB_ConnectError(t *testing.T) {
	dialector := gormPostgres.Open("postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable")
	if _, _, err := app.OpenDB(dialector, dbpool.Config{}); err == nil {
		t.Fatal("expected a connect error")
	}
}

// notSQLPool is a gorm.ConnPool that is not a *sql.DB: gorm opens on it but db.DB() reports
// gorm.ErrInvalidDB.
type notSQLPool struct{ gorm.ConnPool }
