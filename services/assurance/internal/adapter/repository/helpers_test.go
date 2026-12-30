package repository_test

import (
	"errors"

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
	case "row": // Rows/Scan
		_ = db.Callback().Row().Before("gorm:row").Register(name, fail)
	case "create":
		_ = db.Callback().Create().Before("gorm:create").Register(name, fail)
	case "update":
		_ = db.Callback().Update().Before("gorm:update").Register(name, fail)
	}
	return boom
}
