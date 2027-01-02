package domain

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Usage prices (gap-025-pricing-usage-price-api). Rating asks Pricing what a quantity of usage
// costs (services/rating/docs/ARCHITECTURE.md s.7); the arithmetic below is exact (math/big
// rationals, no float) and rounds once, to cents, so the answer's tax is authoritative.

// Reasons a usage price cannot be answered. They are outcomes of the question, not faults.
var (
	// ErrNoUsagePrice: the offering has no usage price for the usage type (or is deleted).
	ErrNoUsagePrice = errors.New("offering has no usage price for the usage type")
	// ErrCustomerNotReplicated: the customer's tier is not in the replica (yet). Pricing never
	// guesses a price, and the replica fills when the customer event arrives, so Rating retries.
	ErrCustomerNotReplicated = errors.New("customer is not in the replica")
	// ErrInvalidUsageQuery: the question is not one Pricing can answer (the message names why).
	ErrInvalidUsageQuery = errors.New("invalid usage price query")
)

const (
	// MaxUsageQuantity is the largest quantity of one question (Rating's bound for a usage record).
	MaxUsageQuantity int64 = 1_000_000_000_000
	// MaxUsageTypeLen is the longest usage type (Rating's bound).
	MaxUsageTypeLen = 64
	// usageAmountScale is the number of decimals of a unit amount (column NUMERIC(14, 6)).
	usageAmountScale = 6
	// maxUsageUnitAmount is the exclusive bound of a unit amount (NUMERIC(14, 6): 8 integer digits).
	maxUsageUnitAmount = 100_000_000
)

var usageTypeRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidUsageType reports whether s can name a usage type: 1 to MaxUsageTypeLen letters, digits,
// '.', '_' or '-', starting with a letter or digit (Rating's rule, so every type Rating sends is
// one the catalog could have priced).
func ValidUsageType(s string) bool { return len(s) <= MaxUsageTypeLen && usageTypeRE.MatchString(s) }

// UsagePrice is the price of one unit of a usage type of an offering: a flat unit price, net of
// tax and before any discount. The catalog's usage price (priceType "usage") is a single money
// value with a unit of measure, so there are no tiers or blocks to apply (decision in
// docs/ARCHITECTURE.md s.2).
type UsagePrice struct {
	UsageType string
	// UnitAmount is the decimal price of one unit, e.g. "0.000500" (6 decimals).
	UnitAmount string
	Currency   string
	// TaxCategory is the tax category of the price, empty when the catalog names none.
	TaxCategory string
}

// ParseUsageAmount reads the unit amount of a catalog usage price from its JSON number text (no
// float is involved) and returns it as the 6-decimal string the replica stores. A negative
// amount, one with more than 6 decimals or one too large for the column is an error; zero is a
// free unit.
func ParseUsageAmount(s string) (string, error) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
	if !ok || r.Sign() < 0 {
		return "", fmt.Errorf("usage price %q is not a non-negative amount", s)
	}
	canonical := r.FloatString(usageAmountScale)
	if back, _ := new(big.Rat).SetString(canonical); back.Cmp(r) != 0 {
		return "", fmt.Errorf("usage price %q has more than %d decimals", s, usageAmountScale)
	}
	if r.Cmp(big.NewRat(maxUsageUnitAmount, 1)) >= 0 {
		return "", fmt.Errorf("usage price %q is too large", s)
	}
	return canonical, nil
}

// UsageQuery is the question: the price of Quantity units of the usage type of an offering for a
// customer, as of Date (the moment of the usage, which decides which campaigns apply).
type UsageQuery struct {
	CustomerID string
	OfferingID string
	UsageType  string
	Quantity   int64
	Date       time.Time
}

// Validate reports why the question cannot be answered as asked.
func (q UsageQuery) Validate() error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidUsageQuery, fmt.Sprintf(format, args...))
	}
	switch {
	case ValidateID("customerId", q.CustomerID) != nil:
		return invalid("customerId must be a UUID")
	case ValidateID("offeringId", q.OfferingID) != nil:
		return invalid("offeringId must be a UUID")
	case !ValidUsageType(q.UsageType):
		return invalid("usageType must be 1-%d letters, digits, '.', '_' or '-'", MaxUsageTypeLen)
	case q.Quantity < 1 || q.Quantity > MaxUsageQuantity:
		return invalid("quantity must be a whole number from 1 to %d", MaxUsageQuantity)
	case q.Date.IsZero():
		return invalid("usageDate is required")
	}
	return nil
}

// UsageQuote is the answer for the whole quantity. The amounts are decimal strings with two
// decimals (a JSON number on the wire); TaxRate is the fraction the tax category has in the rate
// table. Tax is exclusive: gross = net + tax, and TaxAmount is authoritative.
type UsageQuote struct {
	Currency  string
	NetAmount string
	TaxAmount string
	TaxRate   string
}

// ratOf is the exact value of a decimal that arrived as a float64 (a rate or percent from the
// configuration or a validated event): its shortest decimal text, so 0.24 is 24/100, not the
// nearest binary fraction. The value is finite (rates and percents are validated).
func ratOf(f float64) *big.Rat {
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(f, 'f', -1, 64))
	return r
}

// roundCents rounds a non-negative amount to whole cents, half up (half away from zero).
func roundCents(amount *big.Rat) *big.Int {
	x := new(big.Rat).Mul(amount, big.NewRat(100, 1))
	x.Add(x, big.NewRat(1, 2))
	return new(big.Int).Quo(x.Num(), x.Denom())
}

// formatCents renders cents as a decimal amount with two decimals ("12.50").
func formatCents(cents *big.Int) string {
	s := cents.String()
	for len(s) < 3 {
		s = "0" + s
	}
	return s[:len(s)-2] + "." + s[len(s)-2:]
}

// QuoteUsage prices Quantity units of a usage price. The discounts are the same as a cart line's
// (a percentage of the list price: the customer's tier first, then each campaign that applies at
// the usage date; they add up instead of compounding and never take the price below zero), but
// they are applied to the whole quantity, because a unit price can be a fraction of a cent:
//
//	net = round2(unit x quantity x (100 - discount%) / 100)    rounded once
//	tax = round2(net x rate of the tax category)               on the rounded net, like a cart
//
// The offering id is matched against the campaigns' offering lists. The region is the customer's
// country (empty when unknown): it selects a region-specific rate of the tax table.
func QuoteUsage(p UsagePrice, q UsageQuery, tier, region string, campaigns []Campaign, tax TaxTable) UsageQuote {
	discount := new(big.Rat).Mul(ratOf(TierDiscount(tier)), big.NewRat(100, 1))
	for _, c := range campaigns {
		if c.AppliesTo(q.OfferingID, q.Date) {
			discount.Add(discount, ratOf(c.Percent))
		}
	}
	if hundred := big.NewRat(100, 1); discount.Cmp(hundred) > 0 {
		discount = hundred
	}
	unit, _ := new(big.Rat).SetString(p.UnitAmount)
	gross := unit.Mul(unit, new(big.Rat).SetInt64(q.Quantity))
	kept := new(big.Rat).Sub(big.NewRat(100, 1), discount)
	net := roundCents(gross.Mul(gross, kept.Quo(kept, big.NewRat(100, 1))))

	rate := tax.Rate(p.TaxCategory, region)
	netAmount := new(big.Rat).SetFrac(net, big.NewInt(100))
	taxCents := roundCents(netAmount.Mul(netAmount, ratOf(rate)))
	return UsageQuote{
		Currency:  p.Currency,
		NetAmount: formatCents(net),
		TaxAmount: formatCents(taxCents),
		TaxRate:   strconv.FormatFloat(rate, 'f', -1, 64),
	}
}
