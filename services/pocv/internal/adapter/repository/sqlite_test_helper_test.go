package repository

import (
	"database/sql"

	"github.com/mattn/go-sqlite3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func init() {
	// The SQLite tests stand in for Postgres; set_config (the audit user, see SetAuditUser) is a
	// Postgres function, so register a stand-in that returns its value.
	sql.Register("sqlite3_set_config", &sqlite3.SQLiteDriver{
		ConnectHook: func(c *sqlite3.SQLiteConn) error {
			return c.RegisterFunc("set_config", func(_, value string, _ bool) string { return value }, true)
		},
	})
}

// openSQLite opens an in-memory SQLite database that understands set_config.
func openSQLite(dsn string) (*gorm.DB, error) {
	return gorm.Open(sqlite.Dialector{DriverName: "sqlite3_set_config", DSN: dsn}, &gorm.Config{})
}
