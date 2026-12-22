package dbpool_test

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	"tmf/pkg/dbpool"
)

// nopDriver lets the tests open a *sql.DB without a database: pool limits are client-side.
type nopDriver struct{}

func (nopDriver) Open(string) (driver.Conn, error) { return nil, driver.ErrBadConn }

func init() { sql.Register("dbpool-nop", nopDriver{}) }

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("dbpool-nop", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestConfigFromEnvDefaults(t *testing.T) {
	got := dbpool.ConfigFromEnv(env(nil))
	want := dbpool.Config{MaxOpenConns: 10, MaxIdleConns: 5, ConnMaxLifetime: 30 * time.Minute, ConnMaxIdleTime: 5 * time.Minute}
	if got != want {
		t.Fatalf("defaults = %+v, want %+v", got, want)
	}
	if got != dbpool.DefaultConfig() {
		t.Fatal("ConfigFromEnv with no env must equal DefaultConfig")
	}
}

func TestConfigFromEnvOverrides(t *testing.T) {
	got := dbpool.ConfigFromEnv(env(map[string]string{
		"DB_MAX_OPEN_CONNS":     "20",
		"DB_MAX_IDLE_CONNS":     "7",
		"DB_CONN_MAX_LIFETIME":  "10m",
		"DB_CONN_MAX_IDLE_TIME": "0s",
	}))
	want := dbpool.Config{MaxOpenConns: 20, MaxIdleConns: 7, ConnMaxLifetime: 10 * time.Minute, ConnMaxIdleTime: 0}
	if got != want {
		t.Fatalf("overrides = %+v, want %+v", got, want)
	}
}

func TestConfigFromEnvInvalidFallsBackToDefault(t *testing.T) {
	for name, m := range map[string]map[string]string{
		"open not a number":  {"DB_MAX_OPEN_CONNS": "many"},
		"open below minimum": {"DB_MAX_OPEN_CONNS": "1"},
		"idle negative":      {"DB_MAX_IDLE_CONNS": "-1"},
		"idle not a number":  {"DB_MAX_IDLE_CONNS": "x"},
		"lifetime bad":       {"DB_CONN_MAX_LIFETIME": "soon"},
		"lifetime negative":  {"DB_CONN_MAX_LIFETIME": "-1m"},
		"idle time bad":      {"DB_CONN_MAX_IDLE_TIME": "5"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := dbpool.ConfigFromEnv(env(m)); got != dbpool.DefaultConfig() {
				t.Fatalf("got %+v, want defaults", got)
			}
		})
	}
}

// Both entry points, the environment and a programmatic Config, must apply the same rules.
func TestPoolRulesHoldOnEnvAndProgrammaticPaths(t *testing.T) {
	def := dbpool.DefaultConfig()
	cases := []struct {
		name string
		env  map[string]string
		cfg  dbpool.Config
		want dbpool.Config
	}{
		{
			name: "open below minimum falls back to default",
			env:  map[string]string{"DB_MAX_OPEN_CONNS": "1"},
			cfg:  dbpool.Config{MaxOpenConns: 1, MaxIdleConns: 5, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
			want: def,
		},
		{
			name: "open zero falls back to default",
			env:  map[string]string{"DB_MAX_OPEN_CONNS": "0"},
			cfg:  dbpool.Config{MaxOpenConns: 0, MaxIdleConns: 5, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
			want: def,
		},
		{
			name: "minimum of 2 is accepted, idle lowered to it",
			env:  map[string]string{"DB_MAX_OPEN_CONNS": "2"},
			cfg:  dbpool.Config{MaxOpenConns: 2, MaxIdleConns: 5, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
			want: dbpool.Config{MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
		},
		{
			name: "idle above open is lowered to open",
			env:  map[string]string{"DB_MAX_OPEN_CONNS": "20", "DB_MAX_IDLE_CONNS": "50"},
			cfg:  dbpool.Config{MaxOpenConns: 20, MaxIdleConns: 50, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
			want: dbpool.Config{MaxOpenConns: 20, MaxIdleConns: 20, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
		},
		{
			name: "idle one above open is lowered to open",
			env:  map[string]string{"DB_MAX_OPEN_CONNS": "8", "DB_MAX_IDLE_CONNS": "9"},
			cfg:  dbpool.Config{MaxOpenConns: 8, MaxIdleConns: 9, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
			want: dbpool.Config{MaxOpenConns: 8, MaxIdleConns: 8, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
		},
		{
			name: "idle equal to open is kept",
			env:  map[string]string{"DB_MAX_OPEN_CONNS": "8", "DB_MAX_IDLE_CONNS": "8"},
			cfg:  dbpool.Config{MaxOpenConns: 8, MaxIdleConns: 8, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
			want: dbpool.Config{MaxOpenConns: 8, MaxIdleConns: 8, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
		},
		{
			name: "negative idle falls back to default",
			env:  map[string]string{"DB_MAX_IDLE_CONNS": "-1"},
			cfg:  dbpool.Config{MaxOpenConns: 10, MaxIdleConns: -1, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
			want: def,
		},
		{
			name: "zero idle (no idling) is valid",
			env:  map[string]string{"DB_MAX_IDLE_CONNS": "0"},
			cfg:  dbpool.Config{MaxOpenConns: 10, MaxIdleConns: 0, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
			want: dbpool.Config{MaxOpenConns: 10, MaxIdleConns: 0, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: def.ConnMaxIdleTime},
		},
		{
			name: "negative lifetime falls back to default",
			env:  map[string]string{"DB_CONN_MAX_LIFETIME": "-1m"},
			cfg:  dbpool.Config{MaxOpenConns: 10, MaxIdleConns: 5, ConnMaxLifetime: -time.Minute, ConnMaxIdleTime: def.ConnMaxIdleTime},
			want: def,
		},
		{
			name: "lifetime of -1ns falls back to default",
			env:  map[string]string{"DB_CONN_MAX_LIFETIME": "-1ns"},
			cfg:  dbpool.Config{MaxOpenConns: 10, MaxIdleConns: 5, ConnMaxLifetime: -time.Nanosecond, ConnMaxIdleTime: def.ConnMaxIdleTime},
			want: def,
		},
		{
			name: "idle time of -1ns falls back to default",
			env:  map[string]string{"DB_CONN_MAX_IDLE_TIME": "-1ns"},
			cfg:  dbpool.Config{MaxOpenConns: 10, MaxIdleConns: 5, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: -time.Nanosecond},
			want: def,
		},
		{
			name: "negative idle time falls back to default",
			env:  map[string]string{"DB_CONN_MAX_IDLE_TIME": "-1s"},
			cfg:  dbpool.Config{MaxOpenConns: 10, MaxIdleConns: 5, ConnMaxLifetime: def.ConnMaxLifetime, ConnMaxIdleTime: -time.Second},
			want: def,
		},
		{
			name: "zero durations (unlimited) are valid",
			env:  map[string]string{"DB_CONN_MAX_LIFETIME": "0", "DB_CONN_MAX_IDLE_TIME": "0s"},
			cfg:  dbpool.Config{MaxOpenConns: 10, MaxIdleConns: 5},
			want: dbpool.Config{MaxOpenConns: 10, MaxIdleConns: 5},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/env", func(t *testing.T) {
			if got := dbpool.ConfigFromEnv(env(tc.env)); got != tc.want {
				t.Fatalf("ConfigFromEnv = %+v, want %+v", got, tc.want)
			}
		})
		t.Run(tc.name+"/programmatic", func(t *testing.T) {
			if got := tc.cfg.Sanitize(); got != tc.want {
				t.Fatalf("Sanitize = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestSanitizeValidConfigIsUnchanged(t *testing.T) {
	if got := dbpool.DefaultConfig().Sanitize(); got != dbpool.DefaultConfig() {
		t.Fatalf("Sanitize changed the defaults: %+v", got)
	}
}

func TestApplySanitizesProgrammaticConfig(t *testing.T) {
	db := openDB(t)
	dbpool.Apply(db, dbpool.Config{MaxOpenConns: 1, MaxIdleConns: 1})
	if got := db.Stats().MaxOpenConnections; got != dbpool.DefaultConfig().MaxOpenConns {
		t.Fatalf("MaxOpenConnections = %d, want the default %d", got, dbpool.DefaultConfig().MaxOpenConns)
	}
}

func TestApplySetsPoolLimits(t *testing.T) {
	db := openDB(t)
	dbpool.Apply(db, dbpool.Config{MaxOpenConns: 12, MaxIdleConns: 3})
	if got := db.Stats().MaxOpenConnections; got != 12 {
		t.Fatalf("MaxOpenConnections = %d, want 12", got)
	}
}

func TestConfigureReadsEnv(t *testing.T) {
	db := openDB(t)
	dbpool.Configure(db, env(map[string]string{"DB_MAX_OPEN_CONNS": "17"}))
	if got := db.Stats().MaxOpenConnections; got != 17 {
		t.Fatalf("MaxOpenConnections = %d, want 17", got)
	}
}

type fakeGorm struct {
	db  *sql.DB
	err error
}

func (f fakeGorm) DB() (*sql.DB, error) { return f.db, f.err }

func TestConfigureGorm(t *testing.T) {
	db := openDB(t)
	if err := dbpool.ConfigureGorm(fakeGorm{db: db}, env(map[string]string{"DB_MAX_OPEN_CONNS": "13"})); err != nil {
		t.Fatal(err)
	}
	if got := db.Stats().MaxOpenConnections; got != 13 {
		t.Fatalf("MaxOpenConnections = %d, want 13", got)
	}
}

func TestConfigureGormDBError(t *testing.T) {
	boom := errors.New("boom")
	err := dbpool.ConfigureGorm(fakeGorm{err: boom}, env(nil))
	if !errors.Is(err, boom) {
		t.Fatalf("ConfigureGorm error = %v, want it to wrap %v", err, boom)
	}
}

// stubDialector lets gorm.Open run without a database: Initialize installs the given pool.
type stubDialector struct {
	gorm.Dialector
	pool gorm.ConnPool
	err  error
}

func (d stubDialector) Initialize(db *gorm.DB) error {
	db.ConnPool = d.pool
	return d.err
}

// notSQLPool is a gorm.ConnPool that is not a *sql.DB: gorm opens on it but db.DB() reports
// gorm.ErrInvalidDB.
type notSQLPool struct{ gorm.ConnPool }

func TestOpenGorm_BoundsPoolAndAppliesOptions(t *testing.T) {
	sqlDB := openDB(t)
	db, err := dbpool.OpenGorm(stubDialector{pool: sqlDB}, env(map[string]string{"DB_MAX_OPEN_CONNS": "13"}),
		&gorm.Config{TranslateError: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := sqlDB.Stats().MaxOpenConnections; got != 13 {
		t.Fatalf("MaxOpenConnections = %d, want 13", got)
	}
	if !db.Config.TranslateError {
		t.Fatal("gorm options were not applied")
	}
}

func TestOpenGorm_OpenError(t *testing.T) {
	boom := errors.New("boom")
	db, err := dbpool.OpenGorm(stubDialector{pool: openDB(t), err: boom}, env(nil))
	if !errors.Is(err, boom) || db != nil {
		t.Fatalf("OpenGorm = %v, %v, want nil handle and %v", db, err, boom)
	}
}

func TestOpenGorm_FailsWhenPoolCannotBeBounded(t *testing.T) {
	db, err := dbpool.OpenGorm(stubDialector{pool: notSQLPool{}}, env(nil))
	if !errors.Is(err, gorm.ErrInvalidDB) {
		t.Fatalf("OpenGorm error = %v, want gorm.ErrInvalidDB", err)
	}
	if db != nil {
		t.Fatal("OpenGorm must not return a handle whose pool is unbounded")
	}
}
