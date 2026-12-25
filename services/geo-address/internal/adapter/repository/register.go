package repository

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/pkg/audituser"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("geo-address")

// Register is the PostgreSQL address register.
type Register struct{ db *gorm.DB }

var _ ports.Register = (*Register)(nil)

// NewRegister returns the register over db.
func NewRegister(db *gorm.DB) *Register { return &Register{db: db} }

// Register stores the address unless its fingerprint is already there and returns its id.
//
// Concurrency: the insert is INSERT ... ON CONFLICT (fingerprint) DO NOTHING. A concurrent insert
// of the same address waits on the unique index until the first one commits or rolls back, then
// either inserts (the first one rolled back) or does nothing (it committed); in the second case
// the id is read back, which under READ COMMITTED sees the committed row. No lock is taken
// beforehand and nothing is read before the insert, so there is no check-then-act window. A
// conflict updates nothing, so a repeated validation adds no audit row.
func (r *Register) Register(ctx context.Context, a domain.Address) (string, error) {
	row := AddressTable{
		ID: domain.NewAddressID(), Fingerprint: a.Key(),
		Street: a.Street, Number: a.Number, City: a.City, Zip: a.Zip, Country: a.Country,
	}
	err := withAuditUser(ctx, r.db, func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "fingerprint"}}, DoNothing: true}).Create(&row)
		if res.Error != nil || res.RowsAffected == 1 {
			return res.Error
		}
		var existing AddressTable
		if err := tx.First(&existing, "fingerprint = ?", row.Fingerprint).Error; err != nil {
			return err
		}
		row.ID = existing.ID
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("db register address failed: %w", err)
	}
	return row.ID, nil
}

// Find returns the address with the id; an id that is not a canonical UUID is unknown without
// asking the database.
func (r *Register) Find(ctx context.Context, id string) (domain.Address, error) {
	if !domain.IsAddressID(id) {
		return domain.Address{}, domain.ErrUnknownAddress
	}
	var row AddressTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Address{}, domain.ErrUnknownAddress
	}
	if err != nil {
		return domain.Address{}, fmt.Errorf("db find address failed: %w", err)
	}
	return domain.Address{Street: row.Street, Number: row.Number, City: row.City, Zip: row.Zip, Country: row.Country}, nil
}

// withAuditUser runs fn in a transaction whose first statement sets app.current_user, so the
// audit trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md s.5).
func withAuditUser(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error) error {
	user := audituser.FromContext(ctx, systemUser)
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}
