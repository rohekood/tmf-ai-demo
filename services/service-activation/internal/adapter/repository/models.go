package repository

import (
	"encoding/json"
	"time"

	"tmf/services/service-activation/internal/core/domain"
)

// ActivationModel is a row of activations.
type ActivationModel struct {
	ID                string `gorm:"primaryKey;type:uuid"`
	ExternalID        string
	ServiceOrderID    string
	ItemID            string
	SagaID            string
	SpecificationID   string
	SpecificationType string
	Characteristics   []byte `gorm:"type:jsonb"`
	State             string
	Reason            string
	ConfigurationRef  string
	TestResult        string
	TestDetail        string
	RolledBack        bool
	CreatedAt         time.Time
	CompletedAt       *time.Time
	UpdatedAt         time.Time
}

// TableName is activations.
func (ActivationModel) TableName() string { return "activations" }

func toModel(a domain.Activation) ActivationModel {
	chars := a.Characteristics
	if chars == nil {
		chars = []domain.Characteristic{}
	}
	// A slice of two string fields: marshalling cannot fail.
	raw, _ := json.Marshal(chars)
	return ActivationModel{
		ID: a.ID, ExternalID: a.ExternalID, ServiceOrderID: a.ServiceOrderID, ItemID: a.ItemID, SagaID: a.SagaID,
		SpecificationID: a.SpecificationID, SpecificationType: a.SpecificationType, Characteristics: raw,
		State: a.State, Reason: a.Reason, ConfigurationRef: a.ConfigurationRef, TestResult: a.TestResult,
		TestDetail: a.TestDetail, RolledBack: a.RolledBack, CreatedAt: a.CreatedAt, CompletedAt: a.CompletedAt,
		UpdatedAt: a.UpdatedAt,
	}
}

func (m ActivationModel) toDomain() domain.Activation {
	var chars []domain.Characteristic
	// The column is written by toModel only: it always holds a JSON array of characteristics.
	_ = json.Unmarshal(m.Characteristics, &chars)
	a := domain.Activation{
		ID: m.ID, ExternalID: m.ExternalID, ServiceOrderID: m.ServiceOrderID, ItemID: m.ItemID, SagaID: m.SagaID,
		SpecificationID: m.SpecificationID, SpecificationType: m.SpecificationType, Characteristics: chars,
		State: m.State, Reason: m.Reason, ConfigurationRef: m.ConfigurationRef, TestResult: m.TestResult,
		TestDetail: m.TestDetail, RolledBack: m.RolledBack, CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
	}
	if m.CompletedAt != nil {
		t := m.CompletedAt.UTC()
		a.CompletedAt = &t
	}
	return a
}

// DeactivationModel is a row of deactivations.
type DeactivationModel struct {
	ID                   string `gorm:"primaryKey;type:uuid"`
	ExternalID           string
	ServiceOrderID       string
	ItemID               string
	SagaID               string
	ActivationExternalID string
	SpecificationID      string
	State                string
	Reason               string
	ConfigurationRef     string
	CreatedAt            time.Time
	CompletedAt          *time.Time
	UpdatedAt            time.Time
}

// TableName is deactivations.
func (DeactivationModel) TableName() string { return "deactivations" }

func toDeactivationModel(d domain.Deactivation) DeactivationModel {
	return DeactivationModel{
		ID: d.ID, ExternalID: d.ExternalID, ServiceOrderID: d.ServiceOrderID, ItemID: d.ItemID, SagaID: d.SagaID,
		ActivationExternalID: d.ActivationExternalID, SpecificationID: d.SpecificationID, State: d.State,
		Reason: d.Reason, ConfigurationRef: d.ConfigurationRef, CreatedAt: d.CreatedAt, CompletedAt: d.CompletedAt, UpdatedAt: d.UpdatedAt,
	}
}

func (m DeactivationModel) toDomain() domain.Deactivation {
	d := domain.Deactivation{
		ID: m.ID, ExternalID: m.ExternalID, ServiceOrderID: m.ServiceOrderID, ItemID: m.ItemID, SagaID: m.SagaID,
		ActivationExternalID: m.ActivationExternalID, SpecificationID: m.SpecificationID, State: m.State,
		Reason: m.Reason, ConfigurationRef: m.ConfigurationRef, CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
	}
	if m.CompletedAt != nil {
		t := m.CompletedAt.UTC()
		d.CompletedAt = &t
	}
	return d
}
