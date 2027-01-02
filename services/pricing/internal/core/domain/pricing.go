// Package domain holds the pricing rules: they are pure functions of a cart's items, the
// replicated list prices and the customer's tier, with no I/O.
package domain

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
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

// TaxTable maps a tax category and a region to a VAT rate. The category is the one the catalog
// carries on an offering's price (TMF620 ProductOfferingPrice.tax[].taxCategory); Pricing owns
// the rates (PRICING_TAX_RATES), so the catalog names what kind of supply it is and Pricing
// decides what that costs where. An offering without a category, or one the table does not
// know, takes Default (PRICING_VAT_RATE).
type TaxTable struct {
	// Default is the rate of an offering without a (known) category, a fraction from 0 to 1.
	Default float64
	// Rates maps "category" or "category@REGION" (normalised by NormalizeTaxKey) to a rate.
	Rates map[string]float64
}

// FlatTax is a table with only the default rate: every offering is taxed at rate.
func FlatTax(rate float64) TaxTable { return TaxTable{Default: rate} }

// taxKey is the Rates key of a category in a region; an empty region is the category's rate
// everywhere.
func taxKey(category, region string) string {
	category = strings.ToLower(strings.TrimSpace(category))
	region = strings.ToUpper(strings.TrimSpace(region))
	if region == "" {
		return category
	}
	return category + "@" + region
}

// Rate returns the rate of a category in a region: the category's rate for that region, else
// its rate for every region, else the default. An empty category is the default.
func (t TaxTable) Rate(category, region string) float64 {
	if strings.TrimSpace(category) == "" {
		return t.Default
	}
	if region != "" {
		if r, ok := t.Rates[taxKey(category, region)]; ok {
			return r
		}
	}
	if r, ok := t.Rates[taxKey(category, "")]; ok {
		return r
	}
	return t.Default
}

// ParseTaxRates reads the rate table: comma-separated "category=rate" or "category@REGION=rate"
// entries, each rate a fraction from 0 to 1 ("reduced=0.10,books@FI=0.1,reduced@FI=0.14"). An
// empty value is an empty table; a malformed entry, an empty category or a duplicate key is an
// error, so a typo fails at startup instead of silently taxing at the default.
func ParseTaxRates(s string) (map[string]float64, error) {
	rates := map[string]float64{}
	if strings.TrimSpace(s) == "" {
		return rates, nil
	}
	for _, entry := range strings.Split(s, ",") {
		name, value, ok := strings.Cut(entry, "=")
		category, region, _ := strings.Cut(name, "@")
		if !ok || strings.TrimSpace(category) == "" || strings.Contains(region, "@") || (strings.Contains(name, "@") && strings.TrimSpace(region) == "") {
			return nil, fmt.Errorf("tax rate entry %q must be category=rate or category@REGION=rate", strings.TrimSpace(entry))
		}
		rate, err := ParseVATRate(value)
		if err != nil || strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("tax rate entry %q: the rate must be a fraction from 0 to 1", strings.TrimSpace(entry))
		}
		key := taxKey(category, region)
		if _, dup := rates[key]; dup {
			return nil, fmt.Errorf("tax rate entry %q is a duplicate of an earlier one", strings.TrimSpace(entry))
		}
		rates[key] = rate
	}
	return rates, nil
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
	// Region selects region-specific tax rates (see TaxTable): the country of the customer's
	// postal address, as replicated from customer-management. Empty when the customer has none,
	// then the category's rate for every region applies.
	Region string
}

// ListPrice is a row of the price replica: the unit price of an offering before any discount.
type ListPrice struct {
	OfferingID string
	Amount     float64
	Currency   string
	// TaxCategory is the tax category of the price (TMF620 taxCategory), empty when the
	// catalog names none.
	TaxCategory string
	// OneTime is the offering's one-time fee (an install fee) next to the recurring price; nil
	// when the offering has none. An offering with only a one-time price has that price as its
	// unit price and no fee.
	OneTime *OneTimeFee
	// UpdatedAt orders the replica writes: the producer's timestamp of the state the price
	// comes from. It is set on writes only; GetPrices leaves it zero.
	UpdatedAt time.Time
}

// OneTimeFee is the one_time catalog price of an offering that also has a recurring price. It
// keeps its own currency and tax category, so VAT follows the fee's category.
type OneTimeFee struct {
	Amount      float64
	Currency    string
	TaxCategory string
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
	// TaxRate is the VAT rate applied to the item (a fraction).
	TaxRate float64
	// OneTime is the item's one-time fee, a separate price (priceType oneTime) with no tier
	// discount and no campaign; nil when the offering has none.
	OneTime *OneTimePrice
}

// OneTimePrice is the one-time fee of a cart item, charged once with the first bill. UnitPrice
// is the net fee of one unit, NetAmount the net fee of the line (UnitPrice x quantity) and
// TaxAmount round2(NetAmount x TaxRate); the tax of the OneTimeTotal is computed per rate and is
// the authoritative one.
type OneTimePrice struct {
	UnitPrice float64
	Currency  string
	TaxRate   float64
	NetAmount float64
	TaxAmount float64
}

// OneTimeTotal is the one-time part of a priced cart, next to the recurring total of the
// PriceUpdate. Tax is exclusive like the recurring one: TotalAmount = NetAmount + TaxAmount.
type OneTimeTotal struct {
	NetAmount   float64
	TaxAmount   float64
	TaxRate     float64
	TotalAmount float64
	Currency    string
}

// PriceUpdate is the priced cart: what cmd.cart.price.update carries. Tax is exclusive: the
// item prices and NetAmount are before tax, TotalAmount is NetAmount + TaxAmount, the gross
// amount the customer pays.
type PriceUpdate struct {
	CartID     string
	ForVersion int
	Items      []ItemPrice
	NetAmount  float64
	TaxAmount  float64
	// TaxRate is the rate of the cart when every item has the same one; when the rates are
	// mixed it is the effective rate TaxAmount / NetAmount (to 4 decimals), and the item prices
	// carry the rate of each line.
	TaxRate     float64
	TotalAmount float64
	Currency    string
	// OneTime is the total of the one-time fees, nil when no item has one. It is not part of
	// the recurring amounts above.
	OneTime *OneTimeTotal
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
// the given tier, less the campaigns that apply at now, then adds VAT: each item is taxed at the rate its tax category has in the table (see
// TaxTable), and the tax is added once per rate on the net of that rate's items:
// tax = sum of round2(net of a rate x that rate), total = round2(net + tax). With one rate
// that is round2(net x rate) on the whole net total. The list prices are net of tax (the
// catalog carries no tax flag). Items with a quantity of zero or less are not priced and do
// not count.
//
// Every discount is a percentage of the list price (the tier discount first, then the campaigns
// in the order given), so they add up instead of compounding, and together they never take the
// unit price below zero.
//
// An offering's one-time fee (ListPrice.OneTime) is priced next to that, never into it: it is
// not discounted by the tier or a campaign, is taxed at the rate of the fee's own tax category,
// and is totalled in PriceUpdate.OneTime (fee x quantity per line, rounded like every amount).
// A fee that is zero, rounds to zero, has no currency or is not in the cart's currency is dropped
// (with a WARN for the last two) and the recurring part is priced as before; Pricing never converts.
func Calculate(s CartSession, prices map[string]ListPrice, tier string, campaigns []Campaign, now time.Time, tax TaxTable) (PriceUpdate, error) {
	rate := TierDiscount(tier)
	update := PriceUpdate{CartID: s.CartID, ForVersion: s.Version}
	var total float64
	netByRate := map[float64]float64{}
	var feeTotal float64
	feeNetByRate := map[float64]float64{}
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
		price := ItemPrice{ItemID: item.ID, UnitPrice: list.Amount, Currency: list.Currency, TaxRate: tax.Rate(list.TaxCategory, s.Region)}
		if rate > 0 {
			price.addDiscount(tier+" tier discount", list.Amount*rate)
		}
		for _, c := range campaigns {
			if c.AppliesTo(item.OfferingID, now) {
				price.addDiscount(c.Name, list.Amount*c.Percent/100)
			}
		}
		if fee := list.OneTime; fee != nil {
			// The fee is its own price: no tier discount, no campaign, the tax rate of its own category.
			// A fee of zero (or that rounds to zero cents) is no fee; one that cannot be totalled with
			// the cart (no currency, or not the cart's) is dropped: it never fails the cart.
			if unit := round2(fee.Amount); unit > 0 {
				if fee.Currency != update.Currency {
					// Debug, not Warn: this runs on every reprice. The catalog replica sync warns once
					// (and no longer stores such a fee); this only guards rows stored before that.
					slog.Debug("dropping one-time fee not in the cart currency", "offeringId", item.OfferingID, "feeCurrency", fee.Currency, "cartCurrency", update.Currency)
				} else {
					line := round2(unit * float64(item.Quantity))
					feeRate := tax.Rate(fee.TaxCategory, s.Region)
					price.OneTime = &OneTimePrice{UnitPrice: unit, Currency: fee.Currency, TaxRate: feeRate, NetAmount: line, TaxAmount: round2(line * feeRate)}
					feeTotal += line
					feeNetByRate[feeRate] += line
				}
			}
		}
		update.Items = append(update.Items, price)
		line := price.UnitPrice * float64(item.Quantity)
		total += line
		netByRate[price.TaxRate] += line
	}
	if len(update.Items) == 0 {
		return PriceUpdate{}, ErrNothingToPrice
	}
	update.NetAmount, update.TaxAmount, update.TaxRate, update.TotalAmount = taxed(total, netByRate)
	if len(feeNetByRate) > 0 {
		net, taxAmount, taxRate, gross := taxed(feeTotal, feeNetByRate)
		update.OneTime = &OneTimeTotal{NetAmount: net, TaxAmount: taxAmount, TaxRate: taxRate, TotalAmount: gross, Currency: update.Currency}
	}
	return update, nil
}

// taxed adds VAT to a net total made of lines of several rates: the tax is the sum over the
// rates of round2(the net of that rate x the rate) and the gross total is round2(net + tax).
// rate is the common rate, or the effective rate tax / net (4 decimals) when the rates are mixed.
func taxed(total float64, netByRate map[float64]float64) (net, tax, rate, gross float64) {
	net = round2(total)
	rates := make([]float64, 0, len(netByRate))
	for r := range netByRate {
		rates = append(rates, r)
	}
	sort.Float64s(rates)
	var taxAmount float64
	for _, r := range rates {
		taxAmount += round2(netByRate[r] * r)
	}
	tax = round2(taxAmount)
	rate = rates[0]
	if len(rates) > 1 && net > 0 {
		rate = math.Round(tax/net*1e4) / 1e4
	} else if len(rates) > 1 {
		rate = 0
	}
	return net, tax, rate, round2(net + tax)
}
