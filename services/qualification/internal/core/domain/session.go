package domain

import "time"

// QualificationSession represents a TMF679 qualification session
// with the catalog price of each offer
type QualificationSession struct {
	ID              string           `json:"id"`
	CustomerID      string           `json:"customerId"`
	Address         Address          `json:"address"`
	QualifiedOffers []QualifiedOffer `json:"qualifiedOffers"`
	Status          string           `json:"status"` // "QUALIFIED", "UNQUALIFIED", "EXPIRED"
	CreatedAt       time.Time        `json:"createdAt"`
	ExpiresAt       time.Time        `json:"expiresAt"`
}

// PriceTypeGeneric marks the catalog base price carried by every offer. Customer-tier
// discounts are applied by services/pricing when the cart is priced, not at qualification.
const PriceTypeGeneric = "generic"

// Offer eligibility values and the human-readable constraints shown to the user
// when an offer cannot be taken at the address.
const (
	EligibilityQualified    = "QUALIFIED"
	EligibilityNotAvailable = "NOT_AVAILABLE"

	ConstraintOutsideServiceArea = "Address outside service area"
	ConstraintInvalidAddress     = "Address not recognised: check street, number, zip and city"
	ConstraintNoFreePorts        = "No free ports at this address"
	ConstraintPricingUnavailable = "Pricing unavailable"

	// ReasonNoOrderableOffer is the session-level unavailability reason when the
	// address qualifies but no offer is QUALIFIED (all failed pricing, or none exist).
	ReasonNoOrderableOffer = "No offering could be ordered at this address"
)

// GISReasonInvalidAddress is the reason geo-address gives (giscontract) when an address is not a
// valid, known address; any other reason, or none, means the address is outside the footprint.
const GISReasonInvalidAddress = "INVALID_ADDRESS"

// GISResult is the answer of the GIS geography check: whether the address is in the footprint
// and, when it is not, why (Reason is empty for a provider that gives none, e.g. mock-gis).
type GISResult struct {
	InFootprint bool
	Reason      string
}

// QualifiedOffer is a catalog offering evaluated for an address. Despite the
// name it also carries NOT_AVAILABLE offers, with Constraints explaining why.
// Price is the generic catalog price, whoever asks (see PriceTypeGeneric).
type QualifiedOffer struct {
	OfferingID   string   `json:"offeringId"`
	OfferingName string   `json:"offeringName"`
	Price        Price    `json:"price"`
	PriceType    string   `json:"priceType"`   // "generic"
	Eligibility  string   `json:"eligibility"` // "QUALIFIED", "NOT_AVAILABLE"
	Constraints  []string `json:"constraints,omitempty"`
}

// Price is a list price
type Price struct {
	Amount      float64 `json:"amount"`
	Currency    string  `json:"currency"`
	TaxIncluded bool    `json:"taxIncluded"`
}
