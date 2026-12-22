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
// worker each service runs: an invalid or too-low value falls back to the default instead of
// starving requests or relay.
//
// Every entry point (the environment, or a programmatic Config such as pocv's app.Config.DBPool)
// goes through Config.Sanitize, so the same rules hold everywhere.
package dbpool

import (
	"database/sql"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"gorm.io/gorm"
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

// ConfigFromEnv reads the limits through getenv and sanitizes them: unset variables keep their
// default, unparsable ones are logged and keep their default, and parsed values go through
// Config.Sanitize.
func ConfigFromEnv(getenv func(string) string) Config {
	cfg := DefaultConfig()
	cfg.MaxOpenConns = intVar(getenv, EnvMaxOpenConns, cfg.MaxOpenConns)
	cfg.MaxIdleConns = intVar(getenv, EnvMaxIdleConns, cfg.MaxIdleConns)
	cfg.ConnMaxLifetime = durationVar(getenv, EnvConnMaxLifetime, cfg.ConnMaxLifetime)
	cfg.ConnMaxIdleTime = durationVar(getenv, EnvConnMaxIdleTime, cfg.ConnMaxIdleTime)
	return cfg.Sanitize()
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

// ConfigureGorm applies ConfigFromEnv(getenv) to the pool under a GORM handle. If the handle
// has no *sql.DB (gorm reports an error), it returns that error: the pool would stay at the
// unbounded database/sql defaults, so callers must fail startup instead of running unbounded.
func ConfigureGorm(g SQLDBProvider, getenv func(string) string) error {
	db, err := g.DB()
	if err != nil {
		return fmt.Errorf("configure database pool: %w", err)
	}
	Configure(db, getenv)
	return nil
}

// OpenGorm opens a GORM handle through dialector (with the given gorm options applied to a
// default gorm.Config) and bounds its pool from the environment. It is the one open-and-bound
// step every GORM service uses: an open error is returned as is, and if the handle has no
// *sql.DB to bound (gorm.ErrInvalidDB) it fails, never returning a handle whose pool is unbounded.
func OpenGorm(dialector gorm.Dialector, getenv func(string) string, opts ...gorm.Option) (*gorm.DB, error) {
	db, err := gorm.Open(dialector, append([]gorm.Option{&gorm.Config{}}, opts...)...)
	if err != nil {
		return nil, err
	}
	if err := ConfigureGorm(db, getenv); err != nil {
		return nil, err
	}
	return db, nil
}

func intVar(getenv func(string) string, name string, def int) int {
	raw := getenv(name)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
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
	if err != nil {
		slog.Warn("invalid database pool setting, using default", "env", name, "value", raw, "default", def.String())
		return def
	}
	return d
}
