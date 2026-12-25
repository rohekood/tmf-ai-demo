// Package domain holds the recommendation rules of the Recommendation service (TMF680, first
// slice): pure functions over the catalog, the customer and what the customer already owns. No
// I/O, no clock: availability of an offering is decided by the adapter that reads the catalog.
package domain

import (
	"errors"
	"slices"
	"strings"
)

// Catalog categories the rules key on (names as the demo catalog seed creates them, compared
// case-insensitively). An access offering is one in Internet or Fiber; devices are customer
// premises equipment such as the router.
const (
	CategoryInternet = "Internet"
	CategoryFiber    = "Fiber"
	CategoryDevices  = "Devices"
)

// Recommendation types (the kind of offer).
const (
	TypeAcquisition = "acquisition"
	TypeUpSell      = "up-sell"
	TypeCrossSell   = "cross-sell"
)

// Rule ids: stable codes a client can switch on (the item's reasonCode).
const (
	RuleStarterAccess = "STARTER_ACCESS"
	RuleNextTier      = "UPSELL_NEXT_TIER"
	RulePremiumTier   = "UPSELL_PREMIUM_TIER"
	RuleDevice        = "CROSSSELL_DEVICE"
)

// Customer tiers that get the premium up-sell rule instead of the next-tier one (the tiers
// Pricing grants a discount). They are matched case-insensitively; reasons use these spellings.
const (
	TierPremium = "Premium"
	TierVIP     = "VIP"
)

// StatusActive is the only customer status that is recommended to.
const StatusActive = "Active"

var (
	// ErrCustomerNotFound: no customer has the id.
	ErrCustomerNotFound = errors.New("customer not found")
	// ErrDependency: a service the recommendation reads from did not answer (or answered
	// something unusable); callers must not read it as "nothing to recommend".
	ErrDependency = errors.New("dependency unavailable")
)

// Offering is a catalog product offering reduced to what the rules read.
type Offering struct {
	ID         string
	Name       string
	Categories []string // category names
	// Recurring is the monthly price (the first recurring price, else the first price) in Currency.
	// It means something only when Priced: an offering without any price is not "free", it is
	// unpriced and is never recommended.
	Recurring float64
	Currency  string
	Priced    bool
	// Available: Active, sellable and inside its validity period now.
	Available bool
}

// hasPrice reports whether the offering has a price the rules can compare: priced, in a named
// currency. A price without a currency cannot be ranked against any other (it would be a currency
// group of its own and sort before every real one), so such an offering is treated as unpriced:
// never recommended, and not a baseline for an up-sell (a held one still counts as held).
func (o Offering) hasPrice() bool { return o.Priced && strings.TrimSpace(o.Currency) != "" }

// InCategory reports whether the offering is in the named category (case-insensitive).
func (o Offering) InCategory(name string) bool {
	return slices.ContainsFunc(o.Categories, func(c string) bool { return strings.EqualFold(c, name) })
}

// IsAccess reports whether the offering is an internet access line (Internet or Fiber).
func (o Offering) IsAccess() bool {
	return o.InCategory(CategoryInternet) || o.InCategory(CategoryFiber)
}

// IsDevice reports whether the offering is customer premises equipment.
func (o Offering) IsDevice() bool { return o.InCategory(CategoryDevices) }

// Customer is what the rules read of a customer.
type Customer struct {
	ID     string
	Tier   string
	Status string
}

// Input is everything one recommendation is computed from.
type Input struct {
	Customer Customer
	// Owned are the offering ids of the products the customer holds.
	Owned []string
	// Catalog is every offering, available or not: an owned offering that was retired since still
	// tells what the customer has.
	Catalog []Offering
}

// Item is one recommended offering with the rule that produced it.
type Item struct {
	Offering Offering
	Type     string
	Rule     string
	Reason   string
}

// Recommend applies the rules and returns up to limit items, best first.
//
//	Rule              Applies when                                Recommends
//	UPSELL_NEXT_TIER  holds access, tier Standard or unknown      the cheapest available access offering dearer than the dearest held, same currency
//	UPSELL_PREMIUM    holds access, tier Premium or VIP           the dearest available access offering, if dearer than the dearest held, same currency
//	CROSSSELL_DEVICE  holds access, holds no device               every available device offering, cheapest first
//	STARTER_ACCESS    holds no access product                     every available access offering, cheapest first
//
// An offering the customer holds, that is not available, or that has no price (or a price
// without a currency) is never recommended. Prices are compared only within one currency: an up-sell looks at the held
// offering's currency (the first one alphabetically if several are held, a deliberate deterministic rule: prices of
// different currencies cannot be compared and the offering carries no purchase date; no up-sell when no held
// access offering is priced), and the cross-sell and acquisition lists are ranked per currency
// (currency code, then price). The order is the table's: up-sell, cross-sell, acquisition (the
// last two never both apply); within a rule cheapest first, ties by id. A customer that is not Active gets nothing.
func Recommend(in Input, limit int) []Item {
	if in.Customer.Status != StatusActive || limit < 1 {
		return nil
	}
	held := holdings(in)
	var candidates []Offering
	for _, o := range in.Catalog {
		if o.Available && o.hasPrice() && !slices.Contains(in.Owned, o.ID) {
			candidates = append(candidates, o)
		}
	}
	slices.SortFunc(candidates, byPrice)

	var items []Item
	if !held.access {
		for _, o := range candidates {
			if o.IsAccess() {
				items = append(items, Item{o, TypeAcquisition, RuleStarterAccess, "the customer has no internet access product yet"})
			}
		}
	} else {
		items = append(items, upSell(in.Customer, held, candidates)...)
		if !held.device {
			for _, o := range candidates {
				if o.IsDevice() {
					items = append(items, Item{o, TypeCrossSell, RuleDevice, "the customer has internet access but no device"})
				}
			}
		}
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return items
}

type holding struct {
	access, device bool
	// priced: a held access offering has a price; currency and topAccess are then the baseline
	// the up-sell compares with (the dearest held price in the first currency alphabetically).
	priced    bool
	currency  string
	topAccess float64
}

func holdings(in Input) holding {
	var h holding
	for _, o := range in.Catalog {
		if !slices.Contains(in.Owned, o.ID) {
			continue
		}
		if o.IsAccess() {
			h.access = true
			h.addPrice(o)
		}
		h.device = h.device || o.IsDevice()
	}
	return h
}

func (h *holding) addPrice(o Offering) {
	if !o.hasPrice() {
		return
	}
	switch c := strings.Compare(currencyKey(o.Currency), currencyKey(h.currency)); {
	case !h.priced || c < 0:
		h.priced, h.currency, h.topAccess = true, o.Currency, o.Recurring
	case c == 0:
		h.topAccess = max(h.topAccess, o.Recurring)
	}
}

// upSell picks the single up-sell offer (candidates are sorted cheapest first).
func upSell(c Customer, h holding, candidates []Offering) []Item {
	if !h.priced {
		return nil
	}
	var dearer []Offering
	for _, o := range candidates {
		if o.IsAccess() && currencyKey(o.Currency) == currencyKey(h.currency) && o.Recurring > h.topAccess {
			dearer = append(dearer, o)
		}
	}
	if len(dearer) == 0 {
		return nil
	}
	for _, tier := range []string{TierPremium, TierVIP} {
		if strings.EqualFold(c.Tier, tier) {
			return []Item{{dearer[len(dearer)-1], TypeUpSell, RulePremiumTier, "a " + tier + " customer is offered the top access tier"}}
		}
	}
	return []Item{{dearer[0], TypeUpSell, RuleNextTier, "the next access tier above the one the customer holds"}}
}

func currencyKey(c string) string { return strings.ToUpper(c) }

// byPrice orders by currency, then cheapest first, ties by id (a stable, deterministic order
// that never ranks one currency's number against another's).
func byPrice(a, b Offering) int {
	if c := strings.Compare(currencyKey(a.Currency), currencyKey(b.Currency)); c != 0 {
		return c
	}
	switch {
	case a.Recurring < b.Recurring:
		return -1
	case a.Recurring > b.Recurring:
		return 1
	}
	return strings.Compare(a.ID, b.ID)
}
