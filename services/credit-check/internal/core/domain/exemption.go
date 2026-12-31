package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// AllCurrencies is the Exemption.Currency of an exemption that holds in every currency. It is not an
// ISO 4217 code, so it can never be mistaken for a market.
const AllCurrencies = "ALL"

// MaxReasonLength bounds the free-text reason of an exemption (in characters).
const MaxReasonLength = 500

// ErrInvalidExemption wraps every validation failure of a new Exemption.
var ErrInvalidExemption = errors.New("invalid credit exemption")

// ErrExemptionNotFound is the answer for an exemption id nobody holds.
var ErrExemptionNotFound = errors.New("credit exemption not found")

// ExemptionStatus is where an exemption stands at a given time.
type ExemptionStatus string

const (
	// ExemptionActive: it is honoured now.
	ExemptionActive ExemptionStatus = "active"
	// ExemptionScheduled: its validity window has not opened yet.
	ExemptionScheduled ExemptionStatus = "scheduled"
	// ExemptionExpired: its validity window has closed.
	ExemptionExpired ExemptionStatus = "expired"
	// ExemptionRevoked: an operator withdrew it; it is kept for the record and never honoured again.
	ExemptionRevoked ExemptionStatus = "revoked"
)

// Exemption approves one customer without scoring, in one currency or in all of them, for a
// validity window. It is data an operator manages through the admin API, with a recorded reason
// and grantor; revoking keeps the row.
type Exemption struct {
	ID         string
	CustomerID string
	// Currency is an upper-case ISO 4217 code, or AllCurrencies.
	Currency  string
	Reason    string
	GrantedBy string
	// ValidFrom opens the window (inclusive); ValidUntil closes it (exclusive), nil = no end.
	ValidFrom  time.Time
	ValidUntil *time.Time
	// RevokedAt and RevokedBy are set once the exemption is withdrawn.
	RevokedAt *time.Time
	RevokedBy string
	CreatedAt time.Time
}

// NewExemption validates a grant. A zero validFrom means now. The customer id and the reason
// must not be blank, the currency is an ISO 4217 code or blank/"ALL" for every currency, and a
// window must end after it starts and not be over already.
func NewExemption(customerID, currency, reason, grantedBy string, validFrom time.Time, validUntil *time.Time, now time.Time) (Exemption, error) {
	e := Exemption{
		CustomerID: CanonicalCustomerID(customerID), Currency: strings.ToUpper(strings.TrimSpace(currency)),
		Reason: strings.TrimSpace(reason), GrantedBy: strings.TrimSpace(grantedBy), ValidFrom: validFrom, ValidUntil: validUntil,
	}
	if e.Currency == "" {
		e.Currency = AllCurrencies
	}
	if e.ValidFrom.IsZero() {
		e.ValidFrom = now
	}
	switch {
	case e.CustomerID == "":
		return Exemption{}, fmt.Errorf("%w: customerId is required", ErrInvalidExemption)
	case utf8.RuneCountInString(e.CustomerID) > 255:
		return Exemption{}, fmt.Errorf("%w: customerId is longer than 255 characters", ErrInvalidExemption)
	case e.Currency != AllCurrencies && !isCurrencyCode(e.Currency):
		return Exemption{}, fmt.Errorf("%w: currency must be a 3-letter ISO 4217 code or %q", ErrInvalidExemption, AllCurrencies)
	case e.Reason == "":
		return Exemption{}, fmt.Errorf("%w: reason is required", ErrInvalidExemption)
	case utf8.RuneCountInString(e.Reason) > MaxReasonLength:
		return Exemption{}, fmt.Errorf("%w: reason is longer than %d characters", ErrInvalidExemption, MaxReasonLength)
	case e.GrantedBy == "":
		return Exemption{}, fmt.Errorf("%w: the grantor is required", ErrInvalidExemption)
	case validUntil != nil && !validUntil.After(e.ValidFrom):
		return Exemption{}, fmt.Errorf("%w: validUntil must be after validFrom", ErrInvalidExemption)
	case validUntil != nil && !validUntil.After(now):
		return Exemption{}, fmt.Errorf("%w: validUntil is already in the past", ErrInvalidExemption)
	}
	return e, nil
}

// isCurrencyCode reports whether code is three upper-case ASCII letters.
func isCurrencyCode(code string) bool {
	if len(code) != 3 {
		return false
	}
	for i := 0; i < 3; i++ {
		if code[i] < 'A' || code[i] > 'Z' {
			return false
		}
	}
	return true
}

// StatusAt reports where the exemption stands at now: revoked wins over everything, then the
// window decides.
func (e Exemption) StatusAt(now time.Time) ExemptionStatus {
	switch {
	case e.RevokedAt != nil:
		return ExemptionRevoked
	case now.Before(e.ValidFrom):
		return ExemptionScheduled
	case e.ValidUntil != nil && !now.Before(*e.ValidUntil):
		return ExemptionExpired
	}
	return ExemptionActive
}

// Covers reports whether the exemption approves the customer in the currency at now: it is
// active, it is the customer's, and its currency is the one asked or every currency. The
// currency is compared normalised (blank is DefaultCurrency, as in a credit check).
func (e Exemption) Covers(customerID, currency string, now time.Time) bool {
	if e.CustomerID != CanonicalCustomerID(customerID) || e.StatusAt(now) != ExemptionActive {
		return false
	}
	return e.Currency == AllCurrencies || e.Currency == NormalizeCurrency(currency)
}

// AnyCovers reports whether one of the exemptions covers the customer in the currency at now.
func AnyCovers(exemptions []Exemption, customerID, currency string, now time.Time) bool {
	for _, e := range exemptions {
		if e.Covers(customerID, currency, now) {
			return true
		}
	}
	return false
}
