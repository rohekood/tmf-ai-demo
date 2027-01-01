package domain

import (
	"strings"

	"tmf/pkg/erasure"
)

// PlaceCharacteristics are the names of the service characteristics that hold the place id of the
// customer's premises (docs/architecture/PERSONAL_DATA.md 3.12): SiteID, which the order
// decomposition derives from the product's Place, and Place itself. The erase removes them from
// the items of the customer's orders, and a late order of an erased customer never stores them.
// The names are compared without regard to case, as the SQL of the erase does.
var PlaceCharacteristics = []string{"SiteID", "Place"}

// IsPlaceCharacteristic reports whether a characteristic named name holds a place id.
func IsPlaceCharacteristic(name string) bool {
	for _, p := range PlaceCharacteristics {
		if strings.EqualFold(name, p) {
			return true
		}
	}
	return false
}

// CanonicalCustomerID is the one form of a customer id the service stores and matches: trimmed, and
// for a uuid lower case and hyphenated (erasure.CanonicalCustomerID, the form the tombstone ledger
// and the erasure confirmation use), so an erase by one form of an id finds the orders written
// under another (PERSONAL_DATA.md 4.13).
func CanonicalCustomerID(id string) string {
	return erasure.CanonicalCustomerID(strings.TrimSpace(id))
}

// Anonymised returns the request as it is stored for a customer who has been erased (4.5): the
// orders stay as the operational record of the network work, under the tombstone id, without the
// place id characteristics. The request itself is not changed.
func (r OrderRequest) Anonymised(tombstone string) OrderRequest {
	r.CustomerID = tombstone
	items := make([]ItemRequest, len(r.Items))
	for i, it := range r.Items {
		var kept []Characteristic
		for _, c := range it.Characteristics {
			if !IsPlaceCharacteristic(c.Name) {
				kept = append(kept, c)
			}
		}
		it.Characteristics = kept
		items[i] = it
	}
	r.Items = items
	return r
}

// IsAnonymised reports whether the order belongs to a customer who was erased: its customer id is
// a tombstone id.
func (o Order) IsAnonymised() bool { return erasure.IsTombstoneID(o.CustomerID) }

// ErasureResult is what one erase of a customer did, in rows.
type ErasureResult struct {
	// Orders is the service orders whose customer id was replaced by the tombstone.
	Orders int64
	// Items is the order items whose place id characteristics were removed.
	Items int64
	// AuditRows is the audit rows redacted.
	AuditRows int64
	// OutboxRows is the outbox rows scrubbed.
	OutboxRows int64
}

// Found reports whether the erase found anything of the customer.
func (r ErasureResult) Found() bool {
	return r.Orders+r.Items+r.AuditRows+r.OutboxRows > 0
}

// Counts is the per-table row counts of the confirmation (docs/interfaces/customer-erasure.json).
func (r ErasureResult) Counts() map[string]int64 {
	return map[string]int64{
		"service_orders":       r.Orders,
		"service_order_items":  r.Items,
		"audit.logged_actions": r.AuditRows,
		"outbox_events":        r.OutboxRows,
	}
}
