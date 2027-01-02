// Package domain is the model of Rating: the charges an order causes, rated from the prices the
// Pricing service put on the order's items. It has no dependency on the database, the broker or
// HTTP.
//
// Rating never prices anything itself. Pricing answered every cart change with the unit price (after
// tier discount and campaigns), the VAT rate of the offering's tax category and, for an install
// fee, the fee's net and tax amount; the cart stored them on its items and the order carries them
// (docs/interfaces/order-management.json, shopping-cart.json). Rating turns them into the money
// lines of the billing account: it multiplies by the quantity and rounds, nothing more.
package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Errors the adapters map: ErrNotFound is a 404, ErrInvalidEvent an event that can never be
// processed (dead-lettered), ErrInvalidRequest a 400.
var (
	ErrNotFound       = errors.New("not found")
	ErrInvalidEvent   = errors.New("invalid event")
	ErrInvalidRequest = errors.New("invalid request")
	// ErrInvalidRating: an operator's request to rate an order by hand names rates that do not fit
	// the order (a 400 whose message says what).
	ErrInvalidRating = errors.New("invalid order rating request")
	// ErrOrderNotCompleted: the stored order is not in state completed (a 409): only a completed
	// order is rated, as only evt.order.management.completed triggers the consumer.
	ErrOrderNotCompleted = errors.New("the order is not completed")
	// ErrOrderRated: the order has charges already (a 409): an order is rated once.
	ErrOrderRated = errors.New("the order is rated already")
	// ErrOrdersDisabled: Rating has no Order Management to read the order from (a 501).
	ErrOrdersDisabled = errors.New("rating an order by hand is not configured")
	// ErrOrdersUnavailable: Order Management could not give the order (a 502).
	ErrOrdersUnavailable = errors.New("order unavailable")
	// ErrNoAccount: Account Payment has no billing account of the customer.
	ErrNoAccount = errors.New("no billing account")
	// ErrAccountUnavailable: Account Payment could not say which account the customer has.
	ErrAccountUnavailable = errors.New("billing account unavailable")
)

// Charge types. A recurring charge is the item's price for one billing period; a oneTime charge
// is the install fee, a separate line charged once (with the first bill).
const (
	TypeRecurring = "recurring"
	TypeOneTime   = "oneTime"
)

// A usage charge (TypeUsage, usage.go) has no order: its UsageID, UsageType and UsageDate are set
// and OrderID and ItemKey are empty; an order charge has the reverse.

const (
	// maxCustomerIDLen bounds the opaque customer id read from an event or a query string.
	maxCustomerIDLen = 128
	// maxItemKeyLen matches the column.
	maxItemKeyLen = 255
	// maxQuantity bounds a line's quantity: a larger one is a malformed cart, not an order.
	maxQuantity = 1_000_000
	// MaxMinor is the largest amount of a charge, 999,999,999.99 in cents (as in Account Payment).
	MaxMinor int64 = 99_999_999_999
)

// Charge is one rated line of an order item: the persisted record on the customer's billing
// account. Amounts are in cents (every currency Pricing prices in has two decimals). Net is the
// price without VAT, Tax the VAT, Gross their sum. It is unique per (OrderID, ItemKey, Type).
type Charge struct {
	ID string
	// CustomerID is the customer the charge is for: the ownership check and the charge's selector
	// (Account Payment keeps one account per customer).
	CustomerID string
	// AccountID is the id of the customer's TMF666 billing account in Account Payment. It is not
	// stored: the use cases fill it (empty when no account lookup is configured or a stored
	// charge's customer has no account).
	AccountID string
	OrderID   string
	// ItemKey is the order item's id, or "#<position>" for an item without one.
	ItemKey    string
	OfferingID string
	Type       string
	Quantity   int64
	// UnitAmount is the net price of one unit.
	UnitAmount int64
	Net        int64
	// TaxRate is the VAT rate as a fraction with four decimals ("0.2000").
	TaxRate  string
	Tax      int64
	Gross    int64
	Currency string
	// UsageID, UsageType and UsageDate are set for a usage charge only: the usage source's record id
	// (the idempotency key), the kind of usage and when it happened.
	UsageID   string
	UsageType string
	UsageDate time.Time
	// Billed is false until an invoice picks the charge up (TMF678 isBilled).
	Billed  bool
	RatedAt time.Time
	// ReversedAt is when the charge was reversed because its order was cancelled (zero when it
	// was not). The charge itself is never changed or deleted: the reversal is a record beside it.
	ReversedAt time.Time
}

// Results of evt.order.management.cancelled (docs/interfaces/order-management.json): an order that
// is cancelled now, or was before (a redelivery), has its charges reversed; not_found has none.
const (
	CancelResultCancelled        = "cancelled"
	CancelResultAlreadyCancelled = "already_cancelled"
)

// OrderCancelled is what Rating reads from evt.order.management.cancelled.
type OrderCancelled struct {
	OrderID string
	Result  string
}

// Validate refuses an event that can never be processed: an orderId that is no UUID.
func (e OrderCancelled) Validate() error {
	if _, err := uuid.Parse(e.OrderID); err != nil {
		return fmt.Errorf("%w: orderId is not a UUID", ErrInvalidEvent)
	}
	return nil
}

// Reverses reports whether the event cancels an order that existed: only then are its charges
// reversed (not_found, or a result this version does not know, changes nothing).
func (e OrderCancelled) Reverses() bool {
	return e.Result == CancelResultCancelled || e.Result == CancelResultAlreadyCancelled
}

// OrderEvent is what Rating reads from evt.order.management.completed: the order, its customer
// and the items exactly as the cart carried them.
type OrderEvent struct {
	OrderID    string
	CustomerID string
	Items      json.RawMessage
}

// Validate refuses an event that can never be processed: an orderId that is no UUID or a
// customerId that is too long. An empty customerId is not invalid here: the use case skips it.
func (e OrderEvent) Validate() error {
	if _, err := uuid.Parse(e.OrderID); err != nil {
		return fmt.Errorf("%w: orderId is not a UUID", ErrInvalidEvent)
	}
	if len(e.CustomerID) > maxCustomerIDLen {
		return fmt.Errorf("%w: customerId is longer than %d", ErrInvalidEvent, maxCustomerIDLen)
	}
	return nil
}

// ValidCustomerID reports whether id can name a customer in a query: not empty, not too long.
func ValidCustomerID(id string) bool { return id != "" && len(id) <= maxCustomerIDLen }

// priceEntry is one entry of an item's itemPrice list (TMF663, docs/interfaces/shopping-cart.json).
type priceEntry struct {
	PriceType string       `json:"priceType"`
	UnitPrice *json.Number `json:"unitPrice"`
	Currency  string       `json:"currency"`
	TaxRate   *json.Number `json:"taxRate"`
	NetAmount *json.Number `json:"netAmount"`
	TaxAmount *json.Number `json:"taxAmount"`
}

type orderItem struct {
	ID         string       `json:"id"`
	OfferingID string       `json:"offeringId"`
	Quantity   *json.Number `json:"quantity"`
	Currency   string       `json:"currency"`
	ItemPrice  []priceEntry `json:"itemPrice"`
}

// Rate turns the order's items into charges. Per item:
//
//   - the recurring itemPrice entry becomes a recurring charge: net = unitPrice x quantity, tax =
//     round(net x taxRate) (half away from zero), gross = net + tax. The entry must carry the
//     taxRate Pricing answered; an item whose recurring price is zero is free and has no charge.
//   - the oneTime entry (the install fee) becomes a oneTime charge with the netAmount and
//     taxAmount Pricing answered, as they are (its taxAmount is authoritative there). The fee is
//     never discounted and carries its own VAT: nothing here applies a discount or a campaign.
//
// An item without an itemPrice entry of a type has no charge of that type. The event is refused
// as a whole (ErrInvalidEvent) when any item cannot be rated, so a malformed order is never
// half rated. Charges come in item order, recurring before oneTime.
func Rate(e OrderEvent, now time.Time) ([]Charge, error) {
	var items []orderItem
	if len(e.Items) > 0 {
		if err := json.Unmarshal(e.Items, &items); err != nil {
			return nil, invalid("items are not a list of objects")
		}
	}
	seen := map[string]bool{}
	var out []Charge
	for i, it := range items {
		key := it.ID
		if key == "" {
			key = "#" + strconv.Itoa(i)
		}
		if len(key) > maxItemKeyLen {
			return nil, invalid("an item id is longer than %d", maxItemKeyLen)
		}
		if seen[key] {
			return nil, invalid("item %q appears twice", key)
		}
		seen[key] = true
		qty, err := quantityOf(it.Quantity)
		if err != nil {
			return nil, err
		}
		base := Charge{
			CustomerID: e.CustomerID, OrderID: e.OrderID, ItemKey: key, OfferingID: it.OfferingID,
			Quantity: qty, RatedAt: now.UTC(),
		}
		for _, typ := range []string{TypeRecurring, TypeOneTime} {
			entry := entryOf(it.ItemPrice, typ)
			if entry == nil {
				continue
			}
			c, ok, err := rateEntry(base, typ, *entry, it.Currency)
			if err != nil {
				return nil, err
			}
			if ok {
				c.ID = uuid.NewString()
				out = append(out, c)
			}
		}
	}
	return out, nil
}

func entryOf(list []priceEntry, typ string) *priceEntry {
	for i := range list {
		if strings.EqualFold(list[i].PriceType, typ) {
			return &list[i]
		}
	}
	return nil
}

// rateEntry rates one price entry into base; ok is false for a free one (no charge).
func rateEntry(base Charge, typ string, p priceEntry, itemCurrency string) (c Charge, ok bool, err error) {
	c = base
	c.Type = typ
	c.Currency = p.Currency
	if c.Currency == "" {
		c.Currency = itemCurrency
	}
	if len(c.Currency) != 3 || strings.ToUpper(c.Currency) != c.Currency {
		return c, false, invalid("item %q has no three-letter currency", c.ItemKey)
	}
	if p.UnitPrice == nil {
		return c, false, invalid("the %s price of item %q lacks its unitPrice", typ, c.ItemKey)
	}
	if c.UnitAmount, err = minorOf(*p.UnitPrice, c.ItemKey, "unitPrice"); err != nil {
		return c, false, err
	}
	// The rate is optional for a free entry only: a zero price has no charge, so no VAT to know
	// (a pre-migration cart's free line must not block its order). A rate that is present must
	// still be valid, and a charge without one is refused below.
	var rate *big.Rat
	if p.TaxRate != nil {
		if rate, err = rateOf(*p.TaxRate, c.ItemKey); err != nil {
			return c, false, err
		}
		c.TaxRate = rate.FloatString(4)
	}

	if typ == TypeRecurring {
		// unitAmount <= MaxMinor and quantity <= maxQuantity: the product cannot overflow int64,
		// the range is checked on the gross below.
		c.Net = c.UnitAmount * c.Quantity
		if rate != nil {
			c.Tax = roundHalfAway(new(big.Rat).Mul(big.NewRat(c.Net, 1), rate))
		}
	} else {
		if p.NetAmount == nil || p.TaxAmount == nil {
			return c, false, invalid("the oneTime price of item %q lacks its netAmount or taxAmount", c.ItemKey)
		}
		if c.Net, err = minorOf(*p.NetAmount, c.ItemKey, "netAmount"); err != nil {
			return c, false, err
		}
		if c.Tax, err = minorOf(*p.TaxAmount, c.ItemKey, "taxAmount"); err != nil {
			return c, false, err
		}
	}
	if c.Net == 0 {
		return c, false, nil
	}
	if rate == nil {
		return c, false, invalid("the %s price of item %q lacks its taxRate", typ, c.ItemKey)
	}
	c.Gross = c.Net + c.Tax
	if c.Gross > MaxMinor {
		return c, false, invalid("the amount of item %q is out of range", c.ItemKey)
	}
	return c, true, nil
}

func quantityOf(n *json.Number) (int64, error) {
	if n == nil {
		return 1, nil
	}
	r, ok := new(big.Rat).SetString(n.String())
	if !ok || !r.IsInt() || r.Sign() <= 0 || r.Num().Cmp(big.NewInt(maxQuantity)) > 0 {
		return 0, invalid("an item has an invalid quantity")
	}
	return r.Num().Int64(), nil
}

// minorOf converts a decimal amount to cents, rounding half away from zero. A negative amount or
// one above MaxMinor is invalid: a refund or a credit is not a charge.
func minorOf(n json.Number, item, field string) (int64, error) {
	r, ok := new(big.Rat).SetString(n.String())
	if !ok || r.Sign() < 0 {
		return 0, invalid("item %q has an invalid %s", item, field)
	}
	if r.Cmp(big.NewRat(MaxMinor, 100)) > 0 {
		return 0, invalid("item %q has an out-of-range %s", item, field)
	}
	return roundHalfAway(r.Mul(r, big.NewRat(100, 1))), nil
}

// rateOf parses a VAT rate, a fraction from 0 to 1.
func rateOf(n json.Number, item string) (*big.Rat, error) {
	r, ok := new(big.Rat).SetString(n.String())
	if !ok || r.Sign() < 0 || r.Cmp(big.NewRat(1, 1)) > 0 {
		return nil, invalid("item %q has an invalid taxRate", item)
	}
	return r, nil
}

// roundHalfAway rounds a non-negative rational to the nearest integer, halves up.
func roundHalfAway(r *big.Rat) int64 {
	n := new(big.Int).Mul(r.Num(), big.NewInt(2))
	n.Add(n, r.Denom())
	n.Quo(n, new(big.Int).Mul(r.Denom(), big.NewInt(2)))
	return n.Int64()
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidEvent, fmt.Sprintf(format, args...))
}

// WithTaxRates returns the order's items with the VAT rate of the recurring itemPrice entries the
// operator named. It is how an order that carries no rate (an order of a quote accepted before the
// quote kept Pricing's rate, gap-025-rating-quote-order-tax-rate) is rated by hand: the rates are
// the operator's reading of the catalog's tax category of each offering, never a default.
//
// rates is keyed by item key (the item's id, or "#<position>" for one without). A rate fills an
// entry that has none; an entry that carries a rate keeps it, and naming one is refused, as is a
// key that matches no item, an item without a recurring entry or an invalid rate (a fraction from 0
// to 1). Everything else in the items is passed on unchanged.
func WithTaxRates(items json.RawMessage, rates map[string]json.Number) (json.RawMessage, error) {
	var list []map[string]json.RawMessage
	if len(items) > 0 {
		if err := json.Unmarshal(items, &list); err != nil {
			return nil, fmt.Errorf("%w: items are not a list of objects", ErrInvalidRating)
		}
	}
	used := map[string]bool{}
	for i, it := range list {
		var id string
		// A missing or non-string id is keyed by position, as Rate does.
		_ = json.Unmarshal(it["id"], &id)
		key := id
		if key == "" {
			key = "#" + strconv.Itoa(i)
		}
		rate, named := rates[key]
		if !named {
			continue
		}
		used[key] = true
		if _, err := rateOf(rate, key); err != nil {
			return nil, fmt.Errorf("%w: item %q has an invalid taxRate", ErrInvalidRating, key)
		}
		var prices []map[string]json.RawMessage
		_ = json.Unmarshal(it["itemPrice"], &prices)
		filled := false
		for _, p := range prices {
			var typ string
			_ = json.Unmarshal(p["priceType"], &typ)
			if !strings.EqualFold(typ, TypeRecurring) {
				continue
			}
			if r, has := p["taxRate"]; has && string(r) != "null" {
				return nil, fmt.Errorf("%w: the recurring price of item %q has a taxRate already", ErrInvalidRating, key)
			}
			p["taxRate"] = json.RawMessage(rate.String())
			filled = true
		}
		if !filled {
			return nil, fmt.Errorf("%w: item %q has no recurring price", ErrInvalidRating, key)
		}
		// prices was decoded from it["itemPrice"] into maps: write them back.
		raw, _ := json.Marshal(prices)
		it["itemPrice"] = raw
	}
	for key := range rates {
		if !used[key] {
			return nil, fmt.Errorf("%w: no item %q in the order", ErrInvalidRating, key)
		}
	}
	if len(rates) == 0 {
		return nil, fmt.Errorf("%w: taxRates names no item", ErrInvalidRating)
	}
	out, _ := json.Marshal(list)
	return out, nil
}
