// Package repository is the PostgreSQL adapter of ports.Register, ports.Gazetteer and ports.Records.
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
	// LastSeenAt is when the address was last validated or read, to the day (domain.TouchAfter).
	// Read-only for GORM: the database default stamps an insert, and touches are written by SQL.
	LastSeenAt time.Time `gorm:"->"`
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// TableName is the addresses table.
func (AddressTable) TableName() string { return "addresses" }

// ValidationTable is a row of address_validations.
type ValidationTable struct {
	ID             string `gorm:"primaryKey;type:uuid"`
	State          string
	Result         string
	ValidationDate time.Time
	Street         string
	Number         string
	City           string
	Zip            string
	Country        string
	Failures       string `gorm:"type:jsonb"`
	Missing        string `gorm:"type:jsonb"`
	Alternatives   string `gorm:"type:jsonb"`
	AddressID      *string
	// ProvideAlternative echoes the request flag.
	ProvideAlternative bool
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// TableName is the address_validations table.
func (ValidationTable) TableName() string { return "address_validations" }

// CheckTable is a row of service_qualification_checks.
type CheckTable struct {
	ID            string `gorm:"primaryKey;type:uuid"`
	State         string
	EffectiveDate time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// TableName is the service_qualification_checks table.
func (CheckTable) TableName() string { return "service_qualification_checks" }

// CheckItemTable is a row of service_qualification_items.
type CheckItemTable struct {
	CheckID         string `gorm:"primaryKey;type:uuid"`
	Position        int    `gorm:"primaryKey;autoIncrement:false"`
	ItemID          string
	SpecificationID string
	Role            string
	Street          string
	Number          string
	City            string
	Zip             string
	Country         string
	Result          string
	ZoneID          string
	Technology      string
	ReasonCode      string
	ReasonLabel     string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// TableName is the service_qualification_items table.
func (CheckItemTable) TableName() string { return "service_qualification_items" }
