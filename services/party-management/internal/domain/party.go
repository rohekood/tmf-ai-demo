package domain

import (
	"context"
	"time"
)

type contextKey string

const UserContextKey contextKey = "user_id"
const AuthContextKey contextKey = "authorization"

// PartyType defines the type of party (Individual or Organization)
type PartyType string

const (
	PartyTypeIndividual   PartyType = "Individual"
	PartyTypeOrganization PartyType = "Organization"
)

// PartyStatus defines the lifecycle state of a party
type PartyStatus string

const (
	PartyStatusInitialized     PartyStatus = "Initialized"
	PartyStatusValidated       PartyStatus = "Validated"
	PartyStatusActive          PartyStatus = "Active"
	PartyStatusDeletionPending PartyStatus = "DeletionPending"
	PartyStatusDeleted         PartyStatus = "Deleted"
	// PartyStatusDeceased is the TMF632 final state of an individual, PartyStatusClosed the one of an organization.
	PartyStatusDeceased PartyStatus = "Deceased"
	PartyStatusClosed   PartyStatus = "Closed"
)

// Party is the base party entity shared by individuals and organizations.
type Party struct {
	ID        string    `json:"id"`
	Type      PartyType `json:"@type"`
	Href      string    `json:"href,omitempty"`
	Status    string    `json:"status,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`

	ContactMediums     []ContactMedium       `json:"contactMediums,omitempty"`
	Identifications    []Identification      `json:"identifications,omitempty"`
	RelatedParties     []RelatedParty        `json:"relatedParties,omitempty"`
	Characteristics    []PartyCharacteristic `json:"characteristics,omitempty"`
	ExternalReferences []ExternalReference   `json:"externalReferences,omitempty"`
	TaxExemptions      []TaxExemption        `json:"taxExemptions,omitempty"`
	Attachments        []Attachment          `json:"attachments,omitempty"`
}

type ContactMedium struct {
	ID              string     `json:"id"`
	PartyID         string     `json:"partyId"`
	MediumType      string     `json:"mediumType"`
	Preferred       bool       `json:"preferred"`
	Value           string     `json:"value"`
	Street1         string     `json:"street1,omitempty"`
	Street2         string     `json:"street2,omitempty"`
	City            string     `json:"city,omitempty"`
	StateOrProvince string     `json:"stateOrProvince,omitempty"`
	Postcode        string     `json:"postcode,omitempty"`
	Country         string     `json:"country,omitempty"`
	ValidForStart   time.Time  `json:"validForStart"`
	ValidForEnd     *time.Time `json:"validForEnd,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

type Identification struct {
	ID                 string     `json:"id"`
	PartyID            string     `json:"partyId"`
	IdentificationType string     `json:"identificationType"`
	IdentificationID   string     `json:"identificationId"`
	IssuingAuthority   string     `json:"issuingAuthority,omitempty"`
	IssuingDate        time.Time  `json:"issuingDate"`
	ValidForStart      time.Time  `json:"validForStart"`
	ValidForEnd        *time.Time `json:"validForEnd,omitempty"`
	CreatedAt          time.Time  `json:"createdAt"`
	UpdatedAt          time.Time  `json:"updatedAt"`
}

type RelatedParty struct {
	ID               string     `json:"id"`
	PartyID          string     `json:"partyId"`
	RelatedPartyID   string     `json:"relatedPartyId"`
	RelatedPartyName string     `json:"relatedPartyName"`
	Role             string     `json:"role"`
	Permissions      []string   `json:"permissions,omitempty"` // stored as JSON array in DB
	ValidForStart    time.Time  `json:"validForStart"`
	ValidForEnd      *time.Time `json:"validForEnd,omitempty"`
	CreatedAt        time.Time  `json:"createdAt"`
	UpdatedAt        time.Time  `json:"updatedAt"`
}

type PartyCharacteristic struct {
	ID        string    `json:"id"`
	PartyID   string    `json:"partyId"`
	Name      string    `json:"name"`
	Value     string    `json:"value"`
	ValueType string    `json:"valueType,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type ExternalReference struct {
	ID                  string    `json:"id"`
	PartyID             string    `json:"partyId"`
	ExternalSystemID    string    `json:"externalSystemId"`
	ExternalReferenceID string    `json:"externalReferenceId"`
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

type TaxExemption struct {
	ID                  string     `json:"id"`
	PartyID             string     `json:"partyId"`
	CertificateNumber   string     `json:"certificateNumber"`
	IssuingJurisdiction string     `json:"issuingJurisdiction"`
	ValidForStart       time.Time  `json:"validForStart"`
	ValidForEnd         *time.Time `json:"validForEnd,omitempty"`
	CreatedAt           time.Time  `json:"createdAt"`
	UpdatedAt           time.Time  `json:"updatedAt"`
}

type Attachment struct {
	ID             string    `json:"id"`
	OwnerID        string    `json:"ownerId"`
	Name           string    `json:"name"`
	MimeType       string    `json:"mimeType"`
	AttachmentType string    `json:"attachmentType"`
	RefType        string    `json:"refType"` // "Internal" or "S3"
	RefID          string    `json:"refId"`   // UUID or URL
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`

	// Helper field for transport; the repository stores it separately from the attachment row
	ContentData []byte `json:"-"`
}

// Individual represents a natural person.
// The type specific fields are persisted separately from the embedded Party by the repository.
type Individual struct {
	Party
	GivenName  string `json:"givenName"`
	FamilyName string `json:"familyName"`
	MiddleName string `json:"middleName,omitempty"`
	BirthDate  string `json:"birthDate,omitempty"`
	Gender     string `json:"gender,omitempty"`
}

// Organization represents a company.
type Organization struct {
	Party
	TradingName      string `json:"tradingName"`
	IsLegalEntity    bool   `json:"isLegalEntity"`
	OrganizationType string `json:"organizationType,omitempty"`
}

// Repository defines the interface for Party storage.
// All methods require context.Context for timeout control, cancellation, and tracing.
type Repository interface {
	// GetParty retrieves any party by ID, regardless of type
	GetParty(ctx context.Context, id string) (*Party, error)

	CreateIndividual(ctx context.Context, ind *Individual) error
	GetIndividual(ctx context.Context, id string) (*Individual, error)
	UpdateIndividual(ctx context.Context, ind *Individual) error

	CreateOrganization(ctx context.Context, org *Organization) error
	GetOrganization(ctx context.Context, id string) (*Organization, error)
	UpdateOrganization(ctx context.Context, org *Organization) error

	SearchParties(ctx context.Context, criteria map[string]any) ([]Party, error)

	// ErasePerson hard-erases the person (docs/architecture/PERSONAL_DATA.md 4, section 3.2) in one
	// transaction that joins the caller's: every row of the party and its attachments' bytes, the
	// references other parties hold to it, the audit copies, the outbox rows that name it, the
	// tombstone and the confirmation. The party must be in one of the erasable statuses (checked under
	// the lock). A party that is gone but was erased before is confirmed again (idempotent); one that
	// never existed is ErrNotFound and leaves no tombstone.
	ErasePerson(ctx context.Context, id string, erasable ...PartyStatus) (ErasureResult, error)
	// IsErased reports whether the party was erased (the tombstone ledger), under the same lock the erase
	// takes, so a caller that sees false and writes is serialised against an erase in flight.
	IsErased(ctx context.Context, id string) (bool, error)
	// DeletedPartyIDs lists, in id order after the cursor, the ids of the parties still in status Deleted:
	// the soft-deleted parties of releases before the hard erase.
	DeletedPartyIDs(ctx context.Context, after string, limit int) ([]string, error)
}
