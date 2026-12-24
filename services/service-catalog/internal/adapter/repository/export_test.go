package repository

import "github.com/golang-migrate/migrate/v4/source"

// SetNewSource swaps the migration source and returns the function that restores it.
func SetNewSource(f func() (source.Driver, error)) (restore func()) {
	old := newSource
	newSource = f
	return func() { newSource = old }
}
