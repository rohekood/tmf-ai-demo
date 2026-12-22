package dbpool_test

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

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
	dbpool.ConfigureGorm(fakeGorm{db: db}, env(map[string]string{"DB_MAX_OPEN_CONNS": "13"}))
	if got := db.Stats().MaxOpenConnections; got != 13 {
		t.Fatalf("MaxOpenConnections = %d, want 13", got)
	}
}

func TestConfigureGormDBError(t *testing.T) {
	// Must not panic; there is no pool to configure.
	dbpool.ConfigureGorm(fakeGorm{err: errors.New("boom")}, env(nil))
}
