package repository

import (
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source"
)

// SetNewSource swaps the migration source and returns the function that restores it.
func SetNewSource(f func() (source.Driver, error)) (restore func()) {
	old := newSource
	newSource = f
	return func() { newSource = old }
}

// Steps runs n migrations (negative n: that many down) against the database at dsn.
func Steps(dsn string, n int) error {
	src, err := newSource()
	if err != nil {
		return err
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, dsn)
	if err != nil {
		return err
	}
	defer func() { _, _ = m.Close() }()
	return m.Steps(n)
}

// SetContentionTimeout replaces the wait bound of an allocation and returns the function that
// restores it.
func SetContentionTimeout(d time.Duration) (restore func()) {
	old := contentionTimeout
	contentionTimeout = d
	return func() { contentionTimeout = old }
}

// SetMaxRounds replaces the bound on the rounds of an allocation and returns the function that
// restores it.
func SetMaxRounds(n int) (restore func()) {
	old := maxRounds
	maxRounds = n
	return func() { maxRounds = old }
}

// WaitBound exposes the bound of one wait for a contender.
var WaitBound = waitBound
