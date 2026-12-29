// Package dbpool bounds a service's database/sql connection pool (POSTGRES_STANDARDS s.4).
//
// Without limits database/sql opens connections without bound, so scaling a service's replicas
// can exhaust Postgres max_connections. Every DB service configures its pool through this package
// so the environment variables and defaults are identical across services:
//
//	DB_MAX_OPEN_CONNS      max open connections            (default 10, minimum 2)
//	DB_MAX_IDLE_CONNS      max idle connections kept       (default 5, 0 disables idling,
//	                                                        capped at DB_MAX_OPEN_CONNS)
//	DB_CONN_MAX_LIFETIME   max age of a connection         (default 30m, 0 = unlimited)
//	DB_CONN_MAX_IDLE_TIME  max idle time of a connection   (default 5m, 0 = unlimited)
//
// Outbox relays hold one connection for the whole claim-publish-mark transaction (FOR UPDATE SKIP
// LOCKED), so a service's pool must always leave connections for request traffic besides the
// relay's. That is why MaxOpenConns has a minimum of 2 and a default well above the single relay
// worker each service runs: a too-low value from the environment stops startup (ConfigFromEnv
// fails fast), and a too-low programmatic value falls back to the default (Sanitize), instead of
// starving requests or relay.
//
// Every entry point (the environment, or a programmatic Config such as pocv's app.Config.DBPool)
// goes through Config.Sanitize, so the same rules hold everywhere.
package dbpool

import (
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"tmf/pkg/envconfig"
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

// Sanitize returns cfg with every out-of-range field replaced, each replacement logged:
//   - MaxOpenConns below 2 (the outbox relay needs one connection, requests another) or
//     MaxIdleConns or a duration below 0 fall back to the default;
//   - MaxIdleConns above MaxOpenConns is lowered to MaxOpenConns (database/sql would clamp it
//     itself; doing it here keeps the logged and reported values truthful).
//
// A zero MaxIdleConns (no idle connections) and zero durations (unlimited) are valid.
func (c Config) Sanitize() Config {
	def := DefaultConfig()
	if c.MaxOpenConns < minOpenConns {
		slog.Warn("invalid database pool setting, using default",
			"setting", "max_open_conns", "value", c.MaxOpenConns, "default", def.MaxOpenConns)
		c.MaxOpenConns = def.MaxOpenConns
	}
	if c.MaxIdleConns < 0 {
		slog.Warn("invalid database pool setting, using default",
			"setting", "max_idle_conns", "value", c.MaxIdleConns, "default", def.MaxIdleConns)
		c.MaxIdleConns = def.MaxIdleConns
	}
	if c.MaxIdleConns > c.MaxOpenConns {
		slog.Warn("database pool max idle connections exceeds max open, lowering it",
			"max_idle_conns", c.MaxIdleConns, "max_open_conns", c.MaxOpenConns)
		c.MaxIdleConns = c.MaxOpenConns
	}
	if c.ConnMaxLifetime < 0 {
		slog.Warn("invalid database pool setting, using default",
			"setting", "conn_max_lifetime", "value", c.ConnMaxLifetime.String(), "default", def.ConnMaxLifetime.String())
		c.ConnMaxLifetime = def.ConnMaxLifetime
	}
	if c.ConnMaxIdleTime < 0 {
		slog.Warn("invalid database pool setting, using default",
			"setting", "conn_max_idle_time", "value", c.ConnMaxIdleTime.String(), "default", def.ConnMaxIdleTime.String())
		c.ConnMaxIdleTime = def.ConnMaxIdleTime
	}
	return c
}

// ConfigFromEnv reads the limits through getenv and fails fast: unset variables keep their
// default, and a variable that is unparsable or out of range (DB_MAX_OPEN_CONNS below 2, a
// negative DB_MAX_IDLE_CONNS or duration) is an error naming it, so a typo in a deployment stops
// the service at startup instead of silently running with a different pool. Only an idle count
// above the open count is lowered (Config.Sanitize). Programmatic Configs stay lenient through
// Config.Sanitize.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := DefaultConfig()
	var err error
	if cfg.MaxOpenConns, err = envconfig.IntAtLeast(EnvMaxOpenConns, getenv(EnvMaxOpenConns), cfg.MaxOpenConns, minOpenConns); err != nil {
		return Config{}, err
	}
	if cfg.MaxIdleConns, err = envconfig.IntAtLeast(EnvMaxIdleConns, getenv(EnvMaxIdleConns), cfg.MaxIdleConns, 0); err != nil {
		return Config{}, err
	}
	if cfg.ConnMaxLifetime, err = envconfig.NonNegativeDuration(EnvConnMaxLifetime, getenv(EnvConnMaxLifetime), cfg.ConnMaxLifetime, "30m"); err != nil {
		return Config{}, err
	}
	if cfg.ConnMaxIdleTime, err = envconfig.NonNegativeDuration(EnvConnMaxIdleTime, getenv(EnvConnMaxIdleTime), cfg.ConnMaxIdleTime, "5m"); err != nil {
		return Config{}, err
	}
	return cfg.Sanitize(), nil
}

// Apply sets the limits of cfg.Sanitize() on db, so no caller can leave the pool below the
// minimum or with idle above open.
func Apply(db *sql.DB, cfg Config) {
	cfg = cfg.Sanitize()
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
}

// Configure applies ConfigFromEnv(getenv) to db, or returns its error and leaves db untouched.
func Configure(db *sql.DB, getenv func(string) string) error {
	cfg, err := ConfigFromEnv(getenv)
	if err != nil {
		return fmt.Errorf("configure database pool: %w", err)
	}
	Apply(db, cfg)
	slog.Info("database pool configured",
		"max_open_conns", cfg.MaxOpenConns, "max_idle_conns", cfg.MaxIdleConns,
		"conn_max_lifetime", cfg.ConnMaxLifetime.String(), "conn_max_idle_time", cfg.ConnMaxIdleTime.String())
	return nil
}

// SQLDBProvider is satisfied by *gorm.DB: it exposes the *sql.DB pool underneath.
type SQLDBProvider interface {
	DB() (*sql.DB, error)
}

// ConfigureGorm applies ConfigFromEnv(getenv) to the pool under a GORM handle. If the handle
// has no *sql.DB (gorm reports an error), it returns that error: the pool would stay at the
// unbounded database/sql defaults, so callers must fail startup instead of running unbounded.
func ConfigureGorm(g SQLDBProvider, getenv func(string) string) error {
	db, err := g.DB()
	if err != nil {
		return fmt.Errorf("configure database pool: %w", err)
	}
	return Configure(db, getenv)
}
