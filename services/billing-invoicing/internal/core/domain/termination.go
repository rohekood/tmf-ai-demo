package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// HeldProductTerminated is why a charge rated at or after the end of its product is held back: the
// product ended, so it is not billed (the charge is not marked billed in Rating: nothing bills it).
const HeldProductTerminated = "productTerminated"

// ErrInvalidEvent marks an event that can never be processed, however often it is redelivered: the
// caller dead-letters it instead of retrying.
var ErrInvalidEvent = errors.New("invalid termination event")

// Termination says that the product sold by the order item OrderID/ItemKey ended at At: its charges
// rated at or after At are not billed. The charges rated before At are the periods the customer
// used (and, for the recurring charge, paid at checkout): they stay on their bill as they are, and
// the unused days of the started period are credited pro-rata (credit.go, docs/ARCHITECTURE.md s.9).
type Termination struct {
	OrderID string
	// ItemKey is the item as Rating keys its charges: the order item's id, or "#<position>" for an
	// item without one. The termination names it as Product Inventory does, the id or the position.
	ItemKey string
	At      time.Time
	// TerminationOrderID is the order that ended the item; CreditSettled is true once the credit of
	// the item was decided (a credit note made, or nothing to credit). Both are read from the
	// repository, an event's Termination leaves them empty.
	TerminationOrderID string
	CreditSettled      bool
}

// Covers reports whether the charge is of the terminated item and was rated at or after the
// termination.
func (t Termination) Covers(rc RatedCharge, ratedAt time.Time) bool {
	return rc.OrderID == t.OrderID && (rc.ItemID == t.ItemKey || rc.ItemID == "#"+t.ItemKey) && !ratedAt.Before(t.At)
}

// TerminationEvent is evt.order.management.termination.requested (docs/interfaces/order-management.json):
// the product order of delete items that ends products of a customer's billing account.
type TerminationEvent struct {
	OrderID    string
	CustomerID string
	Date       time.Time
	Items      json.RawMessage
}

// Terminations returns the account (the customer id: Rating keys its charges by it) and the
// terminations of the event, one per delete item. An event without a customer, a date or a delete item,
// or one whose delete item names no order item, is an ErrInvalidEvent.
func (e TerminationEvent) Terminations() (account string, out []Termination, err error) {
	if !ValidAccountID(e.CustomerID) || e.Date.IsZero() {
		return "", nil, fmt.Errorf("%w: order %s names no customer or no termination date", ErrInvalidEvent, e.OrderID)
	}
	var items []struct {
		Action          string `json:"action"`
		OriginalOrderID string `json:"originalOrderId"`
		OriginalItemID  string `json:"originalItemId"`
	}
	if err := json.Unmarshal(e.Items, &items); err != nil {
		return "", nil, fmt.Errorf("%w: order %s items: %v", ErrInvalidEvent, e.OrderID, err)
	}
	for i, it := range items {
		if it.Action != "delete" {
			continue
		}
		if strings.TrimSpace(it.OriginalOrderID) == "" || strings.TrimSpace(it.OriginalItemID) == "" {
			return "", nil, fmt.Errorf("%w: order %s item %d names no order item it ends", ErrInvalidEvent, e.OrderID, i)
		}
		out = append(out, Termination{OrderID: it.OriginalOrderID, ItemKey: it.OriginalItemID, At: e.Date.UTC()})
	}
	if len(out) == 0 {
		return "", nil, fmt.Errorf("%w: order %s has no delete item", ErrInvalidEvent, e.OrderID)
	}
	return e.CustomerID, out, nil
}
