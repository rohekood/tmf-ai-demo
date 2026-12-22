// Package dbpool bounds a service's database/sql connection pool (POSTGRES_STANDARDS s.4).
//
// Without limits database/sql opens connections without bound, so scaling a service's replicas
// can exhaust Postgres max_connections. Every DB service configures its pool through this package
// so the environment variables and defaults are identical across services:
//
//	DB_MAX_OPEN_CONNS      max open connections            (default 10, minimum 2)
//	DB_MAX_IDLE_CONNS      max idle connections kept       (default 5, 0 disables idling)
//	DB_CONN_MAX_LIFETIME   max age of a connection         (default 30m, 0 = unlimited)
//	DB_CONN_MAX_IDLE_TIME  max idle time of a connection   (default 5m, 0 = unlimited)
//
// Outbox relays hold one connection for the whole claim-publish-mark transaction (FOR UPDATE SKIP
// LOCKED), so a service's pool must always leave connections for request traffic besides the
// relay's. That is why MaxOpenConns has a minimum of 2 and a default well above the single relay
// worker each service runs: an invalid or too-low value falls back to the default instead of
// starving requests or relay.
package dbpool

import (
	"database/sql"
	"log/slog"
	"strconv"
	"time"
)

// Environment variable names, shared by every service.
const (
	EnvMaxOpenConns    = "DB_MAX_OPEN_CONNS"
	EnvMaxIdleConns    = "DB_MAX_IDLE_CONNS"
	EnvConnMaxLifetime = "DB_CONN_MAX_LIFETIME"
	EnvConnMaxIdleTime = "DB_CONN_MAX_IDLE_TIME"
)

// minOpenConns is the smallest MaxOpenConns accepted: one connection for the outbox relay's
// transaction and at least one for everything else.
const minOpenConns = 2

// Config holds the pool limits.
type Config struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{
		MaxOpenConns:    10,
		MaxIdleConns:    5,
		ConnMaxLifetime: 30 * time.Minute,
		ConnMaxIdleTime: 5 * time.Minute,
	}
}

// ConfigFromEnv reads the limits through getenv; unset variables keep their default and invalid
// ones are logged and keep their default.
func ConfigFromEnv(getenv func(string) string) Config {
	cfg := DefaultConfig()
	cfg.MaxOpenConns = intVar(getenv, EnvMaxOpenConns, cfg.MaxOpenConns, minOpenConns)
	cfg.MaxIdleConns = intVar(getenv, EnvMaxIdleConns, cfg.MaxIdleConns, 0)
	cfg.ConnMaxLifetime = durationVar(getenv, EnvConnMaxLifetime, cfg.ConnMaxLifetime)
	cfg.ConnMaxIdleTime = durationVar(getenv, EnvConnMaxIdleTime, cfg.ConnMaxIdleTime)
	return cfg
}

// Apply sets the limits on db.
func Apply(db *sql.DB, cfg Config) {
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
}

// Configure applies ConfigFromEnv(getenv) to db.
func Configure(db *sql.DB, getenv func(string) string) {
	cfg := ConfigFromEnv(getenv)
	Apply(db, cfg)
	slog.Info("database pool configured",
		"max_open_conns", cfg.MaxOpenConns, "max_idle_conns", cfg.MaxIdleConns,
		"conn_max_lifetime", cfg.ConnMaxLifetime.String(), "conn_max_idle_time", cfg.ConnMaxIdleTime.String())
}

// SQLDBProvider is satisfied by *gorm.DB: it exposes the *sql.DB pool underneath.
type SQLDBProvider interface {
	DB() (*sql.DB, error)
}

// ConfigureGorm applies ConfigFromEnv(getenv) to the pool under a GORM handle. DB() cannot fail
// for the postgres driver's *sql.DB pool; if it ever does, that is logged and the pool is left
// at the database/sql defaults rather than failing startup.
func ConfigureGorm(g SQLDBProvider, getenv func(string) string) {
	db, err := g.DB()
	if err != nil {
		slog.Error("cannot configure database pool", "error", err)
		return
	}
	Configure(db, getenv)
}

func intVar(getenv func(string) string, name string, def, minimum int) int {
	raw := getenv(name)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < minimum {
		slog.Warn("invalid database pool setting, using default", "env", name, "value", raw, "default", def)
		return def
	}
	return n
}

func durationVar(getenv func(string) string, name string, def time.Duration) time.Duration {
	raw := getenv(name)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		slog.Warn("invalid database pool setting, using default", "env", name, "value", raw, "default", def.String())
		return def
	}
	return d
}
