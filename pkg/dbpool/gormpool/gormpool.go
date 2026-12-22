// Package gormpool opens a GORM handle with its connection pool bounded (pkg/dbpool).
//
// It is a separate package so that pkg/dbpool itself stays free of gorm: modules that only
// bound a *sql.DB (or a handle through dbpool.SQLDBProvider) do not import gorm.
package gormpool

import (
	"gorm.io/gorm"

	"tmf/pkg/dbpool"
)

// Open opens a GORM handle through dialector with the given gorm options, starting from a zero
// gorm.Config (a *gorm.Config option replaces that default as a whole; it is not merged), and
// bounds its pool from the environment with dbpool.ConfigureGorm. It is the one open-and-bound
// step every GORM service uses: an open error is returned as is, and if the handle has no
// *sql.DB to bound (gorm.ErrInvalidDB) it fails, never returning a handle whose pool is
// unbounded.
func Open(dialector gorm.Dialector, getenv func(string) string, opts ...gorm.Option) (*gorm.DB, error) {
	db, err := gorm.Open(dialector, append([]gorm.Option{&gorm.Config{}}, opts...)...)
	if err != nil {
		return nil, err
	}
	if err := dbpool.ConfigureGorm(db, getenv); err != nil {
		return nil, err
	}
	return db, nil
}
