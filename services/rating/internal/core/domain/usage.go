package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Errors of usage rating. The adapters map them: ErrInvalidUsage is a 400, ErrUsageConflict a 409,
// ErrNoUsagePrice a 422, ErrPriceUnavailable a 502 and ErrUsageDisabled a 503.
var (
	// ErrInvalidUsage is a usage record that can never be rated as sent.
	ErrInvalidUsage = errors.New("invalid usage record")
	// ErrUsageConflict is a usage id that is already rated with different content: the usage source
	// reused an id, which is a bug on its side and never silently replaces a record.
	ErrUsageConflict = errors.New("usage id already used with other content")
	// ErrNoUsagePrice is Pricing's answer that the offering has no price for this usage type.
	ErrNoUsagePrice = errors.New("no usage price")
	// ErrPriceUnavailable is a failure to get Pricing's answer (unreachable, refused, or an answer
	// that cannot be read): the caller may retry, nothing was stored.
	ErrPriceUnavailable = errors.New("usage price unavailable")
	// ErrUsageDisabled is returned when the service has no Pricing to price usage with.
	ErrUsageDisabled = errors.New("usage rating is not configured")
)

// TypeUsage is the charge type of a rated usage record (TMF635 Usage): the price of the quantity
// used, a separate line on the billing account.
const TypeUsage = "usage"

const (
	maxOfferingIDLen = 128
	maxUsageTypeLen  = 64
	// MaxUsageQuantity bounds the quantity of one usage record (units of the usage type, such as
	// megabytes or minutes): a larger one is a malformed record.
	MaxUsageQuantity int64 = 1_000_000_000_000
)

var usageTypeRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// UsageRecord is one usage event reported by the usage source (a mediation system or an
// operator): the customer (the billing account's id), the offering whose usage price applies, the
// kind of usage and how much of it. Its ID is the source's id of the record and is unique: rating
// is idempotent per ID.
type UsageRecord struct {
	ID         string
	CustomerID string
	OfferingID string
	// Type names the usage (the catalog's usage price of the offering), such as "data" or "voice".
	Type string
	// Quantity is the amount used, a positive whole number of the type's unit.
	Quantity int64
	// Date is when the usage happened.
	Date time.Time
}

// Validate refuses a record that can never be rated as sent.
func (u UsageRecord) Validate() error {
	if _, err := uuid.Parse(u.ID); err != nil {
		return fmt.Errorf("%w: id is not a UUID", ErrInvalidUsage)
	}
	if !ValidCustomerID(u.CustomerID) {
		return fmt.Errorf("%w: billingAccount.id must be 1-%d characters", ErrInvalidUsage, maxCustomerIDLen)
	}
	if u.OfferingID == "" || len(u.OfferingID) > maxOfferingIDLen {
		return fmt.Errorf("%w: productOffering.id must be 1-%d characters", ErrInvalidUsage, maxOfferingIDLen)
	}
	if len(u.Type) > maxUsageTypeLen || !usageTypeRE.MatchString(u.Type) {
		return fmt.Errorf("%w: usageType must be 1-%d letters, digits, '.', '_' or '-'", ErrInvalidUsage, maxUsageTypeLen)
	}
	if u.Quantity < 1 || u.Quantity > MaxUsageQuantity {
		return fmt.Errorf("%w: quantity must be a whole number from 1 to %d", ErrInvalidUsage, MaxUsageQuantity)
	}
	if u.Date.IsZero() {
		return fmt.Errorf("%w: usageDate is required", ErrInvalidUsage)
	}
	return nil
}

// Same reports whether c is the charge of this very record (the same customer, offering, type,
// quantity and date, to the microsecond the database keeps): a redelivery, not a reused id.
func (u UsageRecord) Same(c Charge) bool {
	return c.CustomerID == u.CustomerID && c.OfferingID == u.OfferingID && c.UsageType == u.Type &&
		c.Quantity == u.Quantity && c.UsageDate.Equal(u.Date.Truncate(time.Microsecond))
}

// UsagePriceQuery is what Rating asks Pricing: the price of Quantity units of the usage type of an
// offering for a customer on a date.
type UsagePriceQuery struct {
	CustomerID string
	OfferingID string
	UsageType  string
	Quantity   int64
	Date       time.Time
}

// UsagePriceAnswer is Pricing's answer for the whole quantity: the net amount after the customer's
// tier discount and campaigns, the VAT rate of the offering's tax category and the tax amount, as
// Pricing computed them (its tax amount is authoritative, as for the install fee). Rating adds no
// price logic of its own.
type UsagePriceAnswer struct {
	Currency  string       `json:"currency"`
	NetAmount *json.Number `json:"netAmount"`
	TaxAmount *json.Number `json:"taxAmount"`
	TaxRate   *json.Number `json:"taxRate"`
}

// RateUsage turns Pricing's answer for the record into a usage charge. A usage priced at zero (net
// amount 0) is free: its charge is a zero charge (no tax, gross 0) that is already billed, stored
// so that a redelivery is recognised and a reused id is a conflict. A malformed answer is
// ErrPriceUnavailable.
func RateUsage(u UsageRecord, a UsagePriceAnswer, now time.Time) (c Charge, err error) {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrPriceUnavailable, fmt.Sprintf(format, args...))
	}
	if len(a.Currency) != 3 || strings.ToUpper(a.Currency) != a.Currency {
		return c, bad("the answer has no three-letter currency")
	}
	if a.NetAmount == nil || a.TaxAmount == nil {
		return c, bad("the answer lacks its netAmount or taxAmount")
	}
	c = Charge{
		ID: uuid.NewString(), CustomerID: u.CustomerID, OfferingID: u.OfferingID, Type: TypeUsage,
		UsageID: u.ID, UsageType: u.Type, UsageDate: u.Date.UTC().Truncate(time.Microsecond),
		Quantity: u.Quantity, Currency: a.Currency, RatedAt: now.UTC(),
	}
	if c.Net, err = minorOf(*a.NetAmount, u.ID, "netAmount"); err != nil {
		return c, bad("the netAmount is not an amount")
	}
	if c.Tax, err = minorOf(*a.TaxAmount, u.ID, "taxAmount"); err != nil {
		return c, bad("the taxAmount is not an amount")
	}
	if c.Net == 0 {
		c.Tax, c.Gross, c.TaxRate, c.Billed = 0, 0, "0.0000", true
		return c, nil
	}
	if a.TaxRate == nil {
		return c, bad("the answer lacks its taxRate")
	}
	var rate *big.Rat
	if rate, err = rateOf(*a.TaxRate, u.ID); err != nil {
		return c, bad("the taxRate is not a rate")
	}
	c.TaxRate = rate.FloatString(4)
	c.Gross = c.Net + c.Tax
	if c.Gross > MaxMinor {
		return c, bad("the amount is out of range")
	}
	return c, nil
}

// Free reports whether the charge is a free usage (a stored zero charge).
func (c Charge) Free() bool { return c.Type == TypeUsage && c.Net == 0 }
