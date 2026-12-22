package main

import (
	"errors"
	"testing"

	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// notSQLPool is a gorm.ConnPool that is not a *sql.DB: gorm opens fine on it but cannot expose a
// *sql.DB to bound, which is what db.DB() reports as gorm.ErrInvalidDB.
type notSQLPool struct{ gorm.ConnPool }

func TestBindDB_FailsWhenPoolCannotBeBounded(t *testing.T) {
	dialector := gormPostgres.New(gormPostgres.Config{Conn: notSQLPool{}})
	db, err := bindDB(dialector, func(string) string { return "" })
	if !errors.Is(err, gorm.ErrInvalidDB) {
		t.Fatalf("bindDB error = %v, want gorm.ErrInvalidDB", err)
	}
	if db != nil {
		t.Fatal("bindDB must not return a handle whose pool is unbounded")
	}
}
