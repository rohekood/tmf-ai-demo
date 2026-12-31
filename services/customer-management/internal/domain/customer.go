package domain

import (
	"context"
	"encoding/json"
	"time"
)

type contextKey string

const UserContextKey contextKey = "user_id"

// CustomerStatus represents the lifecycle state of a customer.
type CustomerStatus string

const (
	CustomerStatusActive    CustomerStatus = "Active"
	CustomerStatusSuspended CustomerStatus = "Suspended"
	CustomerStatusClosed    CustomerStatus = "Closed"
)

// KeepsParty reports whether a customer in this status keeps its person from being erased: every
// status but Closed and Suspended. One definition for the erasure (a person is erased with its last
// such customer) and for the party deletion check, so the two cannot drift.
func (s CustomerStatus) KeepsParty() bool {
	return s != CustomerStatusClosed && s != CustomerStatusSuspended
}

// Customer represents a party playing a customer role.
type Customer struct {
	ID                   string                   `json:"id"`
	Name                 string                   `json:"name"` // Display name
	Status               CustomerStatus           `json:"status"`
	StatusReason         string                   `json:"statusReason,omitempty"`
	ValidForStart        time.Time                `json:"validForStart"`
	ValidForEnd          *time.Time               `json:"validForEnd,omitempty"`
	PartyID              string                   `json:"partyId"`
	PartyType            string                   `json:"partyType"` // Individual or Organization
	CreatedAt            time.Time                `json:"createdAt"`
	UpdatedAt            time.Time                `json:"updatedAt"`
	Accounts             []CustomerAccount        `json:"accounts,omitempty"`
	CreditProfiles       []CreditProfile          `json:"creditProfiles,omitempty"`
	ContactMediums       []ContactMedium          `json:"contactMediums,omitempty"`
	Characteristics      []CustomerCharacteristic `json:"characteristics,omitempty"`
	PrivacyConsents      []PrivacyConsent         `json:"privacyConsents,omitempty"`
	RelatedParties       []RelatedParty           `json:"relatedParties,omitempty"`
	PaymentMethods       []PaymentMethod          `json:"paymentMethods,omitempty"`
	MarketSegments       []MarketSegment          `json:"marketSegments,omitempty"`
	CustomerInteractions []CustomerInteraction    `json:"customerInteractions,omitempty"`
}

// IsActive checks if the customer is active at the given time.
func (c *Customer) IsActive(t time.Time) bool {
	if c.Status != CustomerStatusActive {
		return false
	}
	if !c.ValidForStart.IsZero() && t.Before(c.ValidForStart) {
		return false
	}
	if c.ValidForEnd != nil && t.After(*c.ValidForEnd) {
		return false
	}
	return true
}

// CustomerAccount represents a billing or financial relationship.
type CustomerAccount struct {
	ID            string    `json:"id"`
	CustomerID    string    `json:"customerId"`
	Name          string    `json:"name"`
	AccountStatus string    `json:"accountStatus"`
	AccountType   string    `json:"accountType"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
	BillFormat    string    `json:"billFormat"`
	BillingCycle  string    `json:"billingCycle"`
}

// CreditProfile provides information regarding the customer's creditworthiness.
type CreditProfile struct {
	ID                string     `json:"id"`
	CustomerID        string     `json:"customerId"`
	CreditProfileDate time.Time  `json:"creditProfileDate"`
	CreditRiskScore   int        `json:"creditRiskScore"`
	CreditScore       int        `json:"creditScore"`
	ValidForStart     time.Time  `json:"validForStart"`
	ValidForEnd       *time.Time `json:"validForEnd,omitempty"`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
}

// ContactMedium represents customer-specific contact information.
type ContactMedium struct {
	ID              string     `json:"id"`
	CustomerID      string     `json:"customerId"`
	MediumType      string     `json:"mediumType"` // e.g., Email, Phone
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

// CustomerCharacteristic represents a dynamic attribute of a customer.
type CustomerCharacteristic struct {
	ID         string    `json:"id"`
	CustomerID string    `json:"customerId"`
	Name       string    `json:"name"`
	Value      string    `json:"value"`
	ValueType  string    `json:"valueType,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

type PrivacyConsent struct {
	ID            string     `json:"id"`
	CustomerID    string     `json:"customerId"`
	ConsentType   string     `json:"consentType"`
	Status        string     `json:"status"`
	ValidForStart time.Time  `json:"validForStart"`
	ValidForEnd   *time.Time `json:"validForEnd,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

type RelatedParty struct {
	ID             string     `json:"id"`
	CustomerID     string     `json:"customerId"`
	RelatedPartyID string     `json:"relatedPartyId"`
	Role           string     `json:"role"`
	Name           string     `json:"name"`
	ValidForStart  time.Time  `json:"validForStart"`
	ValidForEnd    *time.Time `json:"validForEnd,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

type PaymentMethod struct {
	ID            string          `json:"id"`
	CustomerID    string          `json:"customerId"`
	Type          string          `json:"type"`
	Token         string          `json:"-"` // Never expose via default JSON
	Details       json.RawMessage `json:"details"`
	IsDefault     bool            `json:"isDefault"`
	ValidForStart time.Time       `json:"validForStart"`
	ValidForEnd   *time.Time      `json:"validForEnd,omitempty"`
	CreatedAt     time.Time       `json:"createdAt"`
	UpdatedAt     time.Time       `json:"updatedAt"`
}

type MarketSegment struct {
	ID         string `json:"id"`
	CustomerID string `json:"customerId"`
	Name       string `json:"name"`
	Category   string `json:"category"`
}

type CustomerInteraction struct {
	ID              string    `json:"id"`
	CustomerID      string    `json:"customerId"`
	InteractionDate time.Time `json:"interactionDate"`
	Channel         string    `json:"channel"`
	Type            string    `json:"type"`
	Description     string    `json:"description"`
	AgentID         string    `json:"agentId"`
	CreatedAt       time.Time `json:"createdAt"`
}

// Repository defines the interface for Customer storage.
type Repository interface {
	CreateCustomer(ctx context.Context, c *Customer) error
	GetCustomer(ctx context.Context, id string) (*Customer, error)
	PatchCustomer(ctx context.Context, id string, updates map[string]any) error
	DeleteCustomer(ctx context.Context, id string) error
	SearchCustomers(ctx context.Context, criteria map[string]any) ([]Customer, error)
	AddInteraction(ctx context.Context, interaction *CustomerInteraction) error
}
