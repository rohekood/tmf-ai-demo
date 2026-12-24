// Package domain holds the pricing rules: they are pure functions of a cart's items, the
// replicated list prices and the customer's tier, with no I/O.
package domain

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ParseVATRate reads the configured VAT rate: a fraction from 0 to 1 (0.2 is 20%). An empty
// value means no tax (0), so a deployment that does not configure one prices as before.
func ParseVATRate(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	rate, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(rate) || rate < 0 || rate > 1 {
		return 0, fmt.Errorf("VAT rate %q must be a fraction from 0 to 1 (0.2 is 20%%)", s)
	}
	return rate, nil
}

// Customer tiers. The discount rates were ported from services/qualification
// (usecase/pricing.go getTierDiscount) when Pricing took ownership of them. The rounding was
// not ported but settled: Pricing rounds to cents and is authoritative; qualification was
// aligned to the same steps.
const (
	TierStandard = "Standard"
	TierPremium  = "Premium"
	TierVIP      = "VIP"
)

// TierDiscount returns the discount rate of a customer tier; an unknown tier gets none.
func TierDiscount(tier string) float64 {
	switch tier {
	case TierVIP:
		return 0.20
	case TierPremium:
		return 0.10
	default:
		return 0
	}
}

// Campaign is a promotion replicated from the campaign events: a percentage off the list price
// of the offerings it covers, valid in a time window. Pricing keeps it as a replica; it never
// asks a promotion service.
type Campaign struct {
	ID   string
	Name string
	// Percent is the reduction of the list price, above 0 and at most 100.
	Percent float64
	// OfferingIDs are the offerings the campaign covers; empty means every offering.
	OfferingIDs []string
	// ValidFrom and ValidTo bound the campaign: it applies from ValidFrom (inclusive) until
	// ValidTo (exclusive); a zero bound is open.
	ValidFrom, ValidTo time.Time
	// UpdatedAt orders the replica writes (the producer's timestamp); GetCampaigns leaves it zero.
	UpdatedAt time.Time
}

// ErrInvalidCampaign: a campaign has no UUID id, no name or a percentage outside (0, 100], or ends
// before it starts. Such an event can never be applied, so it is not retried.
var ErrInvalidCampaign = errors.New("invalid campaign")

// ErrInvalidID: an identifier of an event is not a UUID. The replica keys are UUID columns, so
// such an event can never be stored and is dead-lettered, not retried.
var ErrInvalidID = errors.New("invalid id")

// ValidateID reports whether id is a UUID (canonical 36-character form); what names it in the
// error. An empty id is reported as missing.
func ValidateID(what, id string) error {
	if id == "" {
		return fmt.Errorf("%w: %s has no id", ErrInvalidID, what)
	}
	if _, err := uuid.Parse(id); err != nil || len(id) != 36 {
		return fmt.Errorf("%w: %s id %q is not a UUID", ErrInvalidID, what, id)
	}
	return nil
}

// Validate reports why a campaign cannot be applied.
func (c Campaign) Validate() error {
	switch {
	case ValidateID("campaign", c.ID) != nil:
		return fmt.Errorf("%w: %w", ErrInvalidCampaign, ValidateID("campaign", c.ID))
	case strings.TrimSpace(c.Name) == "":
		return fmt.Errorf("%w: no name", ErrInvalidCampaign)
	case math.IsNaN(c.Percent) || c.Percent <= 0 || c.Percent > 100:
		return fmt.Errorf("%w: percent %v is not in (0, 100]", ErrInvalidCampaign, c.Percent)
	case !c.ValidTo.IsZero() && !c.ValidFrom.IsZero() && !c.ValidTo.After(c.ValidFrom):
		return fmt.Errorf("%w: validTo is not after validFrom", ErrInvalidCampaign)
	}
	return nil
}

// AppliesTo reports whether the campaign reduces the price of the offering at the given time.
func (c Campaign) AppliesTo(offeringID string, at time.Time) bool {
	if (!c.ValidFrom.IsZero() && at.Before(c.ValidFrom)) || (!c.ValidTo.IsZero() && !at.Before(c.ValidTo)) {
		return false
	}
	if len(c.OfferingIDs) == 0 {
		return true
	}
	for _, id := range c.OfferingIDs {
		if id == offeringID {
			return true
		}
	}
	return false
}

// Reasons a cart cannot be priced. They are outcomes, not faults: the cart keeps the prices it
// has, and the next cart change (a new evt.cart.session.updated) is priced again.
var (
	// ErrNothingToPrice: the cart has no item with a positive quantity.
	ErrNothingToPrice = errors.New("cart has nothing to price")
	// ErrNoPrice: an offering of the cart is not in the price replica (yet).
	ErrNoPrice = errors.New("offering has no price in the replica")
	// ErrMixedCurrency: the items are priced in more than one currency, so no single total exists.
	ErrMixedCurrency = errors.New("cart items are priced in different currencies")
)

// CartItem is one line of the cart as carried by evt.cart.session.updated.
type CartItem struct {
	ID         string
	OfferingID string
	Quantity   int
}

// CartSession is the state of a cart that Pricing prices. Version is the cart's optimistic-lock
// version; the answer carries it back as ForVersion so the cart can drop a stale answer.
type CartSession struct {
	CartID     string
	CustomerID string
	Version    int
	Items      []CartItem
}

// ListPrice is a row of the price replica: the unit price of an offering before any discount.
type ListPrice struct {
	OfferingID string
	Amount     float64
	Currency   string
	// UpdatedAt orders the replica writes: the producer's timestamp of the state the price
	// comes from. It is set on writes only; GetPrices leaves it zero.
	UpdatedAt time.Time
}

// Discount is a named reduction of a unit price (Amount is negative).
type Discount struct {
	Name   string
	Amount float64
}

// ItemPrice is the price of one cart item: UnitPrice is after the discounts.
type ItemPrice struct {
	ItemID    string
	UnitPrice float64
	Currency  string
	Discounts []Discount
}

// PriceUpdate is the priced cart: what cmd.cart.price.update carries. Tax is exclusive: the
// item prices and NetAmount are before tax, TotalAmount is NetAmount + TaxAmount, the gross
// amount the customer pays.
type PriceUpdate struct {
	CartID      string
	ForVersion  int
	Items       []ItemPrice
	NetAmount   float64
	TaxAmount   float64
	TaxRate     float64
	TotalAmount float64
	Currency    string
}

// addDiscount takes off (a positive amount, rounded to cents) from the unit price under the
// given name, at most what is left of it.
func (p *ItemPrice) addDiscount(name string, off float64) {
	off = math.Min(round2(off), p.UnitPrice)
	if off <= 0 {
		return
	}
	p.Discounts = append(p.Discounts, Discount{Name: name, Amount: -off})
	p.UnitPrice = round2(p.UnitPrice - off)
}

// round2 rounds to cents, the precision of every amount column, half away from zero. The
// relative nudge makes a true half cent that binary floating point holds a hair below (0.35 x
// 10% is 3.4999999999999996 cents) round up like its decimal value says; it is a billion times
// smaller than a cent, so it moves no other value.
func round2(v float64) float64 { return math.Round(v*100*(1+1e-12)) / 100 }

// Calculate prices a cart from the replicated list prices (by offering id) for a customer of
// the given tier, less the campaigns that apply at now, then adds VAT at vatRate (a fraction, see ParseVATRate) once on the net total:
// tax = round2(net * vatRate), total = round2(net + tax). The list prices are net of tax (the
// catalog carries no tax flag). Items with a quantity of zero or less are not priced and do
// not count.
//
// Every discount is a percentage of the list price (the tier discount first, then the campaigns
// in the order given), so they add up instead of compounding, and together they never take the
// unit price below zero.
func Calculate(s CartSession, prices map[string]ListPrice, tier string, campaigns []Campaign, now time.Time, vatRate float64) (PriceUpdate, error) {
	rate := TierDiscount(tier)
	update := PriceUpdate{CartID: s.CartID, ForVersion: s.Version}
	var total float64
	for _, item := range s.Items {
		if item.Quantity <= 0 {
			continue
		}
		list, ok := prices[item.OfferingID]
		if !ok {
			return PriceUpdate{}, fmt.Errorf("%w: %s", ErrNoPrice, item.OfferingID)
		}
		if update.Currency == "" {
			update.Currency = list.Currency
		} else if update.Currency != list.Currency {
			return PriceUpdate{}, ErrMixedCurrency
		}
		price := ItemPrice{ItemID: item.ID, UnitPrice: list.Amount, Currency: list.Currency}
		if rate > 0 {
			price.addDiscount(tier+" tier discount", list.Amount*rate)
		}
		for _, c := range campaigns {
			if c.AppliesTo(item.OfferingID, now) {
				price.addDiscount(c.Name, list.Amount*c.Percent/100)
			}
		}
		update.Items = append(update.Items, price)
		total += price.UnitPrice * float64(item.Quantity)
	}
	if len(update.Items) == 0 {
		return PriceUpdate{}, ErrNothingToPrice
	}
	update.NetAmount = round2(total)
	update.TaxRate = vatRate
	update.TaxAmount = round2(update.NetAmount * vatRate)
	update.TotalAmount = round2(update.NetAmount + update.TaxAmount)
	return update, nil
}
