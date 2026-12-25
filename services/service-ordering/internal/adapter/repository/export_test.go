package repository

import (
	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source"

	"tmf/services/service-ordering/internal/core/domain"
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

// ToDomain exposes the item row conversion.
func (m OrderItemModel) ToDomain() (domain.OrderItem, error) { return m.toDomain() }

// ToDomain exposes the resource request row conversion.
func (m ResourceRequestModel) ToDomain() (domain.ResourceRequest, error) { return m.toDomain() }
