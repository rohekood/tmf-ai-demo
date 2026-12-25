// Package repository is the PostgreSQL adapter of ports.PolicyRepository.
package repository

import "time"

// PolicyTable is a stored policy; Rules is a JSON array.
type PolicyTable struct {
	ID              string `gorm:"primaryKey"`
	Name            string `gorm:"not null"`
	Description     string `gorm:"not null"`
	LifecycleStatus string `gorm:"not null"`
	Version         int    `gorm:"not null"`
	Rules           string `gorm:"type:jsonb;not null"`
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// TableName is the policies table.
func (PolicyTable) TableName() string { return "policies" }

// ruleJSON is the stored shape of a rule (the same keys the REST API uses).
type ruleJSON struct {
	Type    string       `json:"ruleType"`
	Subject selectorJSON `json:"subject"`
	Target  selectorJSON `json:"target,omitzero"`
	Max     int          `json:"max,omitempty"`
	Message string       `json:"message,omitempty"`
}

type selectorJSON struct {
	Offering string `json:"offering,omitempty"`
	Category string `json:"category,omitempty"`
}
