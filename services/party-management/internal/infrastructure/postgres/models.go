package postgres

import (
	"encoding/json"
	"time"
)

// Persistence models: the gorm view of the party-management tables. The domain package carries no
// persistence tags (docs/architecture/POSTGRES_STANDARDS.md s.2); mappers.go converts between the
// two. Table and column names are unchanged, so no migration is involved.

type partyModel struct {
	ID        string `gorm:"primaryKey"`
	Type      string `gorm:"not null"`
	Href      string
	Status    string
	CreatedAt time.Time
	UpdatedAt time.Time

	ContactMediums     []contactMediumModel       `gorm:"foreignKey:PartyID"`
	Identifications    []identificationModel      `gorm:"foreignKey:PartyID"`
	RelatedParties     []relatedPartyModel        `gorm:"foreignKey:PartyID"`
	Characteristics    []partyCharacteristicModel `gorm:"foreignKey:PartyID"`
	ExternalReferences []externalReferenceModel   `gorm:"foreignKey:PartyID"`
	TaxExemptions      []taxExemptionModel        `gorm:"foreignKey:PartyID"`
	Attachments        []attachmentModel          `gorm:"foreignKey:OwnerID"`
}

func (partyModel) TableName() string { return "parties" }

type contactMediumModel struct {
	ID              string `gorm:"primaryKey"`
	PartyID         string `gorm:"not null;index"`
	MediumType      string
	Preferred       bool
	Value           string
	Street1         string
	Street2         string
	City            string
	StateOrProvince string
	Postcode        string
	Country         string
	ValidForStart   time.Time
	ValidForEnd     *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

func (contactMediumModel) TableName() string { return "party_contact_mediums" }

type identificationModel struct {
	ID                 string `gorm:"primaryKey"`
	PartyID            string `gorm:"not null;index"`
	IdentificationType string
	IdentificationID   string
	IssuingAuthority   string
	IssuingDate        time.Time
	ValidForStart      time.Time
	ValidForEnd        *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

func (identificationModel) TableName() string { return "identifications" }

type relatedPartyModel struct {
	ID               string `gorm:"primaryKey"`
	PartyID          string `gorm:"not null;index"`
	RelatedPartyID   string
	RelatedPartyName string
	Role             string
	Permissions      []string `gorm:"serializer:json"` // stored as a JSON array
	ValidForStart    time.Time
	ValidForEnd      *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

func (relatedPartyModel) TableName() string { return "related_parties" }

type partyCharacteristicModel struct {
	ID        string `gorm:"primaryKey"`
	PartyID   string `gorm:"not null;index"`
	Name      string
	Value     string
	ValueType string
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (partyCharacteristicModel) TableName() string { return "party_characteristics" }

type externalReferenceModel struct {
	ID                  string `gorm:"primaryKey"`
	PartyID             string `gorm:"not null;index"`
	ExternalSystemID    string `gorm:"index:idx_ext_ref,priority:1"`
	ExternalReferenceID string `gorm:"index:idx_ext_ref,priority:2"`
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

func (externalReferenceModel) TableName() string { return "external_references" }

type taxExemptionModel struct {
	ID                  string `gorm:"primaryKey"`
	PartyID             string `gorm:"not null;index"`
	CertificateNumber   string
	IssuingJurisdiction string
	ValidForStart       time.Time
	ValidForEnd         *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

func (taxExemptionModel) TableName() string { return "party_tax_exemptions" }

type attachmentModel struct {
	ID             string `gorm:"primaryKey"`
	OwnerID        string `gorm:"not null;index"`
	Name           string
	MimeType       string
	AttachmentType string
	RefType        string
	RefID          string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (attachmentModel) TableName() string { return "party_attachments" }

type attachmentContentModel struct {
	ID        string `gorm:"primaryKey"`
	PartyID   string
	Data      []byte `gorm:"type:bytea"`
	CreatedAt time.Time
}

func (attachmentContentModel) TableName() string { return "attachment_contents" }

type outboxEventModel struct {
	ID          string          `gorm:"primaryKey;type:uuid"`
	RoutingKey  string          `gorm:"not null"`
	Payload     json.RawMessage `gorm:"type:jsonb;not null"`
	Headers     json.RawMessage `gorm:"type:jsonb"`
	Status      string          `gorm:"not null;index"`
	CreatedAt   time.Time       `gorm:"autoCreateTime"`
	ProcessedAt *time.Time
}

func (outboxEventModel) TableName() string { return "outbox_events" }
