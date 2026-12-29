package postgres

import (
	"encoding/json"
	"time"
)

// Persistence models (DAOs). They carry the gorm mapping and are the only types gorm sees; the
// domain package stays free of persistence concerns (docs/architecture/POSTGRES_STANDARDS.md s.2).
// Column names derive from the field names through gorm's naming strategy and match the SQL
// migrations exactly: renaming a field here is a schema change.

type customerModel struct {
	ID                   string `gorm:"primaryKey"`
	Name                 string
	Status               string `gorm:"not null"`
	StatusReason         string
	ValidForStart        time.Time
	ValidForEnd          *time.Time
	PartyID              string `gorm:"not null;index"`
	PartyType            string
	CreatedAt            time.Time
	UpdatedAt            time.Time
	Accounts             []customerAccountModel        `gorm:"foreignKey:CustomerID;constraint:OnDelete:CASCADE"`
	CreditProfiles       []creditProfileModel          `gorm:"foreignKey:CustomerID;constraint:OnDelete:CASCADE"`
	ContactMediums       []contactMediumModel          `gorm:"foreignKey:CustomerID;constraint:OnDelete:CASCADE"`
	Characteristics      []customerCharacteristicModel `gorm:"foreignKey:CustomerID;constraint:OnDelete:CASCADE"`
	PrivacyConsents      []privacyConsentModel         `gorm:"foreignKey:CustomerID;constraint:OnDelete:CASCADE"`
	RelatedParties       []relatedPartyModel           `gorm:"foreignKey:CustomerID;constraint:OnDelete:CASCADE"`
	PaymentMethods       []paymentMethodModel          `gorm:"foreignKey:CustomerID;constraint:OnDelete:CASCADE"`
	MarketSegments       []marketSegmentModel          `gorm:"foreignKey:CustomerID;constraint:OnDelete:CASCADE"`
	CustomerInteractions []customerInteractionModel    `gorm:"foreignKey:CustomerID;constraint:OnDelete:CASCADE"`
}

func (customerModel) TableName() string { return "customers" }

type customerAccountModel struct {
	ID            string `gorm:"primaryKey"`
	CustomerID    string `gorm:"not null;index"`
	Name          string
	AccountStatus string
	AccountType   string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	BillFormat    string
	BillingCycle  string
}

func (customerAccountModel) TableName() string { return "customer_accounts" }

type creditProfileModel struct {
	ID                string `gorm:"primaryKey"`
	CustomerID        string `gorm:"not null;index"`
	CreditProfileDate time.Time
	CreditRiskScore   int
	CreditScore       int
	ValidForStart     time.Time
	ValidForEnd       *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

func (creditProfileModel) TableName() string { return "credit_profiles" }

type contactMediumModel struct {
	ID              string `gorm:"primaryKey"`
	CustomerID      string `gorm:"not null;index"`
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

func (contactMediumModel) TableName() string { return "contact_mediums" }

type customerCharacteristicModel struct {
	ID         string `gorm:"primaryKey"`
	CustomerID string `gorm:"not null;index"`
	Name       string
	Value      string
	ValueType  string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

func (customerCharacteristicModel) TableName() string { return "customer_characteristics" }

type privacyConsentModel struct {
	ID            string `gorm:"primaryKey"`
	CustomerID    string `gorm:"not null;index"`
	ConsentType   string
	Status        string
	ValidForStart time.Time
	ValidForEnd   *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

func (privacyConsentModel) TableName() string { return "privacy_consents" }

type relatedPartyModel struct {
	ID             string `gorm:"primaryKey"`
	CustomerID     string `gorm:"not null;index"`
	RelatedPartyID string
	Role           string
	Name           string
	ValidForStart  time.Time
	ValidForEnd    *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (relatedPartyModel) TableName() string { return "related_parties" }

type paymentMethodModel struct {
	ID            string `gorm:"primaryKey"`
	CustomerID    string `gorm:"not null;index"`
	Type          string
	Token         string
	Details       json.RawMessage `gorm:"type:jsonb"`
	IsDefault     bool
	ValidForStart time.Time
	ValidForEnd   *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

func (paymentMethodModel) TableName() string { return "payment_methods" }

type marketSegmentModel struct {
	ID         string `gorm:"primaryKey"`
	CustomerID string `gorm:"not null;index"`
	Name       string
	Category   string
}

func (marketSegmentModel) TableName() string { return "market_segments" }

type customerInteractionModel struct {
	ID              string `gorm:"primaryKey"`
	CustomerID      string `gorm:"not null;index"`
	InteractionDate time.Time
	Channel         string
	Type            string
	Description     string
	AgentID         string
	CreatedAt       time.Time
}

func (customerInteractionModel) TableName() string { return "customer_interactions" }

type outboxEventModel struct {
	ID          string `gorm:"primaryKey"`
	RoutingKey  string
	Payload     json.RawMessage `gorm:"type:jsonb"`
	Headers     json.RawMessage `gorm:"type:jsonb"`
	Status      string
	CreatedAt   time.Time
	ProcessedAt *time.Time
}

func (outboxEventModel) TableName() string { return "outbox_events" }

// erasureRequestModel is a row of the erasure completion ledger (migration 000017). The services list
// and the confirmations are jsonb.
type erasureRequestModel struct {
	RequestID        string `gorm:"primaryKey"`
	CustomerRef      string
	IDEncrypted      string
	KeyVersion       string
	State            string
	RequestedBy      string
	RequestedAt      time.Time
	DeletedAt        *time.Time
	CompletedAt      *time.Time
	VoidedAt         *time.Time
	VoidReason       *string
	VoidedBy         *string
	VoidApprovedBy   *string
	ExpectedServices json.RawMessage `gorm:"type:jsonb"`
	Confirmations    json.RawMessage `gorm:"type:jsonb"`
	Attempts         int
	LastAttemptAt    *time.Time
	LastError        *string
}

func (erasureRequestModel) TableName() string { return "erasure_requests" }
