package domain

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// ErrInvalidBureauReport wraps the refusal of a bureau report that cannot be used: a negative
// count or amount, a non-finite amount, or a currency that is not the one asked for. The message
// never carries the reported values.
var ErrInvalidBureauReport = errors.New("invalid credit bureau report")

// BureauQuery is what Credit Check asks the credit bureau: whose report, and the currency the
// arrears must be reported in. The platform has no exchange rates, so the bureau converts or
// refuses.
type BureauQuery struct {
	// CustomerID is the platform's opaque customer id. A real adapter maps it to the bureau's
	// subject key (docs/interfaces/external/credit-bureau.md section 2.1).
	CustomerID string
	// Currency is the ISO 4217 code (upper case) of the request being assessed.
	Currency string
}

// BureauReport is what an outside credit agency reports about a subject: the facts the rules score
// that only an agency knows. A subject the agency has no record of has the zero-count report
// (no defaults, no arrears) in the asked currency, not an error.
type BureauReport struct {
	// DefaultsLast24Months counts missed-payment defaults in the last 24 months, >= 0.
	DefaultsLast24Months int
	// ArrearsAmount is the overdue balance today, >= 0 and finite, in Currency.
	ArrearsAmount float64
	// Currency is the ISO 4217 code of ArrearsAmount: it must be the asked currency.
	Currency string
}

// Validate checks a report against the query it answers. It is the platform's guard against an
// adapter that passes a bad answer on.
func (r BureauReport) Validate(q BureauQuery) error {
	switch {
	case r.DefaultsLast24Months < 0:
		return fmt.Errorf("%w: negative defaults count", ErrInvalidBureauReport)
	case r.ArrearsAmount < 0 || math.IsNaN(r.ArrearsAmount) || math.IsInf(r.ArrearsAmount, 0):
		return fmt.Errorf("%w: arrears is negative or not a finite number", ErrInvalidBureauReport)
	case !strings.EqualFold(strings.TrimSpace(r.Currency), q.Currency):
		return fmt.Errorf("%w: reported in currency %q, asked for %q", ErrInvalidBureauReport, r.Currency, q.Currency)
	}
	return nil
}
