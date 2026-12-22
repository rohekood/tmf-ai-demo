package gormpool_test

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"gorm.io/gorm"

	"tmf/pkg/dbpool/gormpool"
)

// nopDriver lets the tests open a *sql.DB without a database: pool limits are client-side.
type nopDriver struct{}

func (nopDriver) Open(string) (driver.Conn, error) { return nil, driver.ErrBadConn }

func init() { sql.Register("gormpool-nop", nopDriver{}) }

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("gormpool-nop", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// stubDialector lets gorm.Open run without a database: Initialize installs the given pool.
type stubDialector struct {
	gorm.Dialector
	pool gorm.ConnPool
	err  error
}

func (stubDialector) Name() string { return "stub" }

func (d stubDialector) Initialize(db *gorm.DB) error {
	db.ConnPool = d.pool
	return d.err
}

// notSQLPool is a gorm.ConnPool that is not a *sql.DB: gorm opens on it but db.DB() reports
// gorm.ErrInvalidDB.
type notSQLPool struct{ gorm.ConnPool }

func TestOpen_BoundsPoolAndAppliesOptions(t *testing.T) {
	sqlDB := openDB(t)
	db, err := gormpool.Open(stubDialector{pool: sqlDB}, env(map[string]string{"DB_MAX_OPEN_CONNS": "13"}),
		&gorm.Config{SkipDefaultTransaction: true, DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := sqlDB.Stats().MaxOpenConnections; got != 13 {
		t.Fatalf("MaxOpenConnections = %d, want 13", got)
	}
	if !db.SkipDefaultTransaction {
		t.Fatal("gorm options were not applied")
	}
}

func TestOpen_OpenError(t *testing.T) {
	boom := errors.New("boom")
	db, err := gormpool.Open(stubDialector{pool: openDB(t), err: boom}, env(nil))
	if !errors.Is(err, boom) || db != nil {
		t.Fatalf("Open = %v, %v, want nil handle and %v", db, err, boom)
	}
}

func TestOpen_FailsWhenPoolCannotBeBounded(t *testing.T) {
	db, err := gormpool.Open(stubDialector{pool: notSQLPool{}}, env(nil), &gorm.Config{DisableAutomaticPing: true})
	if !errors.Is(err, gorm.ErrInvalidDB) {
		t.Fatalf("Open error = %v, want gorm.ErrInvalidDB", err)
	}
	if db != nil {
		t.Fatal("Open must not return a handle whose pool is unbounded")
	}
}
