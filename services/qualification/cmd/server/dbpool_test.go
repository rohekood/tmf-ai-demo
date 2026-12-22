package main

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// runCapturingDB runs the service against a real Postgres until it is ready, then stops it and
// returns the *sql.DB the service opened.
func runCapturingDB(t *testing.T, extra map[string]string) *sql.DB {
	t.Helper()
	var captured *sql.DB
	old := sqlOpen
	sqlOpen = func(driver, dsn string) (*sql.DB, error) {
		db, err := old(driver, dsn)
		captured = db
		return db, err
	}
	t.Cleanup(func() { sqlOpen = old })

	vars := map[string]string{
		"POSTGRES_URL": newDB(t),
		"RABBITMQ_URL": rabbitURL(t),
		"REDIS_ADDR":   miniredis.RunT(t).Addr(),
	}
	for k, v := range extra {
		vars[k] = v
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := run(ctx, env(vars)); err != nil {
		t.Fatalf("run: %v", err)
	}
	if captured == nil {
		t.Fatal("service did not open a database")
	}
	return captured
}

func TestRun_AppliesPoolSettingsFromEnv(t *testing.T) {
	db := runCapturingDB(t, map[string]string{"DB_MAX_OPEN_CONNS": "7"})
	if got := db.Stats().MaxOpenConnections; got != 7 {
		t.Fatalf("MaxOpenConnections = %d, want 7", got)
	}
}

func TestRun_DefaultPoolLimits(t *testing.T) {
	db := runCapturingDB(t, nil)
	if got := db.Stats().MaxOpenConnections; got != 10 {
		t.Fatalf("MaxOpenConnections = %d, want 10", got)
	}
}
