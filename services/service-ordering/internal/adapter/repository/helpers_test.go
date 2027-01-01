package repository_test

import (
	"errors"
	"strconv"
	"strings"
	"sync/atomic"

	"gorm.io/gorm"
)

// failOn makes every statement of the kind (query, create, update) on the table fail with the
// returned error.
func failOn(db *gorm.DB, kind, table string) error {
	boom := errors.New("injected " + kind + " failure on " + table)
	fail := func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			_ = tx.AddError(boom)
		}
	}
	name := "fail:" + kind + ":" + table
	switch kind {
	case "query":
		_ = db.Callback().Query().Before("gorm:query").Register(name, fail)
	case "create":
		_ = db.Callback().Create().Before("gorm:create").Register(name, fail)
	case "update":
		_ = db.Callback().Update().Before("gorm:update").Register(name, fail)
	}
	return boom
}

var failCounter atomic.Int64

// failSQL makes every statement whose SQL contains substr (raw statements and scans; the SQL of a
// model operation is built later, use failOn for those) fail with the returned error.
func failSQL(db *gorm.DB, substr string) error {
	boom := errors.New("injected failure on " + substr)
	fail := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), substr) {
			_ = tx.AddError(boom)
		}
	}
	n := strconv.FormatInt(failCounter.Add(1), 10)
	_ = db.Callback().Raw().Before("gorm:raw").Register("failsql:raw:"+n, fail)
	_ = db.Callback().Row().Before("gorm:row").Register("failsql:row:"+n, fail)
	_ = db.Callback().Query().Before("gorm:query").Register("failsql:query:"+n, fail)
	return boom
}
