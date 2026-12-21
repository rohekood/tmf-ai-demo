package domain

import "time"

// QualificationSession represents a TMF679 qualification session
// with customer-specific pricing calculated at qualification time
type QualificationSession struct {
	ID              string           `json:"id"`
	CustomerID      string           `json:"customerId"`
	Address         Address          `json:"address"`
	QualifiedOffers []QualifiedOffer `json:"qualifiedOffers"`
	Status          string           `json:"status"` // "QUALIFIED", "UNQUALIFIED", "EXPIRED"
	CreatedAt       time.Time        `json:"createdAt"`
	ExpiresAt       time.Time        `json:"expiresAt"`
}

// Price type discriminators. "generic" is the catalog base price shown to
// anonymous (unauthenticated) users; "customer" is the segment/tier-adjusted
// price computed for an authenticated customer.
const (
	PriceTypeGeneric  = "generic"
	PriceTypeCustomer = "customer"
)

// Offer eligibility values and the human-readable constraints shown to the user
// when an offer cannot be taken at the address.
const (
	EligibilityQualified    = "QUALIFIED"
	EligibilityNotAvailable = "NOT_AVAILABLE"

	ConstraintOutsideServiceArea = "Address outside service area"
	ConstraintNoFreePorts        = "No free ports at this address"
	ConstraintPricingUnavailable = "Pricing unavailable"

	// ReasonNoOrderableOffer is the session-level unavailability reason when the
	// address qualifies but no offer is QUALIFIED (all failed pricing, or none exist).
	ReasonNoOrderableOffer = "No offering could be ordered at this address"
)

// QualifiedOffer is a catalog offering evaluated for an address. Despite the
// name it also carries NOT_AVAILABLE offers, with Constraints explaining why.
// Price is either the generic catalog price (anonymous) or the
// customer-specific price (authenticated), indicated by PriceType.
type QualifiedOffer struct {
	OfferingID   string   `json:"offeringId"`
	OfferingName string   `json:"offeringName"`
	Price        Price    `json:"price"`
	PriceType    string   `json:"priceType"`   // "generic" | "customer"
	Eligibility  string   `json:"eligibility"` // "QUALIFIED", "NOT_AVAILABLE"
	Constraints  []string `json:"constraints,omitempty"`
}

// Price represents customer-specific pricing
type Price struct {
	Amount      float64 `json:"amount"`
	Currency    string  `json:"currency"`
	TaxIncluded bool    `json:"taxIncluded"`
}
