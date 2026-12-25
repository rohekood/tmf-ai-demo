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
// Pricing grants a discount).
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
	Recurring float64
	Currency  string
	// Available: Active, sellable and inside its validity period now.
	Available bool
}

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
//	UPSELL_NEXT_TIER  holds access, tier Standard or unknown      the cheapest available access offering dearer than the dearest held
//	UPSELL_PREMIUM    holds access, tier Premium or VIP           the dearest available access offering, if dearer than the dearest held
//	CROSSSELL_DEVICE  holds access, holds no device               every available device offering, cheapest first
//	STARTER_ACCESS    holds no access product                     every available access offering, cheapest first
//
// An offering the customer holds, or that is not available, is never recommended. The order is
// the table's: up-sell, cross-sell, acquisition (the last two never both apply); within a rule
// cheapest first, ties by id. A customer that is not Active gets nothing.
func Recommend(in Input, limit int) []Item {
	if in.Customer.Status != StatusActive || limit < 1 {
		return nil
	}
	held := holdings(in)
	var candidates []Offering
	for _, o := range in.Catalog {
		if o.Available && !slices.Contains(in.Owned, o.ID) {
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
	topAccess      float64 // the dearest held access offering's recurring price
}

func holdings(in Input) holding {
	var h holding
	for _, o := range in.Catalog {
		if !slices.Contains(in.Owned, o.ID) {
			continue
		}
		if o.IsAccess() {
			h.access = true
			h.topAccess = max(h.topAccess, o.Recurring)
		}
		h.device = h.device || o.IsDevice()
	}
	return h
}

// upSell picks the single up-sell offer (candidates are sorted cheapest first).
func upSell(c Customer, h holding, candidates []Offering) []Item {
	var dearer []Offering
	for _, o := range candidates {
		if o.IsAccess() && o.Recurring > h.topAccess {
			dearer = append(dearer, o)
		}
	}
	if len(dearer) == 0 {
		return nil
	}
	if c.Tier == TierPremium || c.Tier == TierVIP {
		return []Item{{dearer[len(dearer)-1], TypeUpSell, RulePremiumTier, "a " + c.Tier + " customer is offered the top access tier"}}
	}
	return []Item{{dearer[0], TypeUpSell, RuleNextTier, "the next access tier above the one the customer holds"}}
}

// byPrice orders cheapest first, ties by id (a stable, deterministic order).
func byPrice(a, b Offering) int {
	switch {
	case a.Recurring < b.Recurring:
		return -1
	case a.Recurring > b.Recurring:
		return 1
	}
	return strings.Compare(a.ID, b.ID)
}
