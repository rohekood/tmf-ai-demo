// Package repository is the PostgreSQL adapter of ports.Register.
package repository

import "time"

// AddressTable is a row of the address register. Fingerprint is domain.Address.Key and is unique.
type AddressTable struct {
	ID          string `gorm:"primaryKey;type:uuid"`
	Fingerprint string `gorm:"not null;uniqueIndex:idx_addresses_fingerprint"`
	Street      string `gorm:"not null"`
	Number      string `gorm:"not null"`
	City        string `gorm:"not null"`
	Zip         string `gorm:"not null"`
	Country     string `gorm:"not null"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// TableName is the addresses table.
func (AddressTable) TableName() string { return "addresses" }
