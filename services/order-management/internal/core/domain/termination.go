package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Product order kinds. A purchase is the order a checkout saga stores (every item is an add); a
// termination is the order a customer (or an operator) places to end products they own: every item
// has action delete and names the product it ends (TMF622, docs/interfaces/order-management.json).
const (
	KindPurchase    = "purchase"
	KindTermination = "termination"
)

// ActionDelete is the TMF622 order item action that ends an existing product.
const ActionDelete = "delete"

// maxTerminationItems bounds the items of one termination order, so a request cannot fill the
// outbox row and the downstream service orders (Service Ordering accepts 50 items per order).
const maxTerminationItems = 20

// Errors of a termination order, mapped by the REST handler: ErrProductNotFound is a 404 (an
// unknown product, one that is another customer's, or one with no owner: the same answer, so the
// API does not reveal which product ids exist), ErrNotTerminable a 409 whose reason says why,
// ErrInvalidRequest a 400 and ErrTerminationUnavailable a 501 (no Product Inventory is configured).
var (
	ErrProductNotFound        = errors.New("product not found")
	ErrNotTerminable          = errors.New("product cannot be terminated")
	ErrInvalidRequest         = errors.New("invalid request")
	ErrTerminationUnavailable = errors.New("product termination is not available: no product inventory is configured")
	// ErrProductInventoryUnavailable is a 502: Product Inventory could not be asked.
	ErrProductInventoryUnavailable = errors.New("product inventory unavailable")
)

// OwnedProduct is a TMF637 product as Product Inventory states it: who owns it and the order item it
// was created for, which is how a termination finds the service and the charges of the product.
type OwnedProduct struct {
	ID         string
	CustomerID string
	OfferingID string
	Status     string
	// OrderID and OrderItemID name the order item (of the order that sold the product) it was
	// created for.
	OrderID     string
	OrderItemID string
}

// StatusTerminated is the TMF637 product status of an ended product.
const StatusTerminated = "terminated"

// TerminationRequest is the TMF622 ProductOrder_Create of a termination as the API read it: the
// product ids, one per item. OwnerID is the customer the caller is limited to (a customer token),
// empty for an operator, who may end the products of any customer.
type TerminationRequest struct {
	OwnerID    string
	ProductIDs []string
	// Note is the caller's free text, kept with the order.
	Note string
}

// Validate refuses a request that names no product, too many, a product id that is not a UUID or
// a product twice.
func (r TerminationRequest) Validate() error {
	if len(r.ProductIDs) == 0 || len(r.ProductIDs) > maxTerminationItems {
		return fmt.Errorf("%w: a termination order needs 1 to %d items", ErrInvalidRequest, maxTerminationItems)
	}
	seen := map[string]bool{}
	for _, id := range r.ProductIDs {
		if _, err := uuid.Parse(id); err != nil {
			return fmt.Errorf("%w: product.id %q is not a UUID", ErrInvalidRequest, id)
		}
		if seen[id] {
			return fmt.Errorf("%w: product %s is named twice", ErrInvalidRequest, id)
		}
		seen[id] = true
	}
	return nil
}

// Termination is a validated termination: the customer who owns every product, and the products.
type Termination struct {
	CustomerID string
	Products   []OwnedProduct
	Note       string
}

// Terminable decides whether the products can be put in a termination order for the request: each
// must be the owner's (a customer's token reaches its own products only; ErrProductNotFound
// otherwise, exactly as for an unknown product), still alive (not terminated), and all of one
// customer (an operator's order is for one customer, whose products they are).
func (r TerminationRequest) Terminable(products []OwnedProduct) (Termination, error) {
	t := Termination{Note: r.Note, Products: products}
	for _, p := range products {
		if p.CustomerID == "" || (r.OwnerID != "" && p.CustomerID != r.OwnerID) {
			return Termination{}, ErrProductNotFound
		}
		if t.CustomerID != "" && p.CustomerID != t.CustomerID {
			return Termination{}, fmt.Errorf("%w: a termination order is for the products of one customer", ErrInvalidRequest)
		}
		t.CustomerID = p.CustomerID
	}
	for _, p := range products {
		if p.Status == StatusTerminated {
			return Termination{}, fmt.Errorf("%w: product %s is terminated already", ErrNotTerminable, p.ID)
		}
	}
	return t, nil
}

// CheckOriginal decides whether the product bought with the order original can be terminated now,
// from what Order Management knows of that order: its service order must be at its end, so that
// there is nothing still being fulfilled that a termination would race (a service order that is
// created or activated after the termination ran would leave a service nobody owns). A completed
// order is terminable once its fulfilment is completed, failed or cancelled (a failed or cancelled
// service order holds no resources, so there is nothing to undo downstream) or when the service order
// reported that it has nothing to fulfil (Fulfilment.NothingToFulfil); a cancelled order is
// terminable (its products were never withdrawn from the inventory, s.1.5); anything else is not.
// ok is false for an order that does not exist here.
func CheckOriginal(original ProductOrder, ok bool, product OwnedProduct) error {
	switch {
	case !ok:
		return fmt.Errorf("%w: the order %s that sold product %s is not known here", ErrNotTerminable, product.OrderID, product.ID)
	case original.Kind == KindTermination:
		return fmt.Errorf("%w: order %s is a termination, not a sale", ErrNotTerminable, original.ID)
	case original.State == StateCancelled:
		return nil
	case original.State != StateCompleted:
		return fmt.Errorf("%w: the order %s that sold product %s is %s", ErrNotTerminable, original.ID, product.ID, original.State)
	case original.Fulfilment == nil:
		return fmt.Errorf("%w: the service order of the order %s has not reported yet, try again when its fulfilment is final", ErrNotTerminable, original.ID)
	case original.Fulfilment.NothingToFulfil:
		// Nothing is being fulfilled and nothing will be: there is no service to race and none to take down.
		return nil
	}
	switch original.Fulfilment.State {
	case FulfilmentCompleted, FulfilmentFailed, FulfilmentCancelled:
		return nil
	}
	return fmt.Errorf("%w: the service order of the order %s is %s, try again when its fulfilment is final", ErrNotTerminable, original.ID, original.Fulfilment.State)
}

// terminationItemJSON is an item as the order stores it and the event carries it.
type terminationItemJSON struct {
	ID              string         `json:"id"`
	Action          string         `json:"action"`
	Product         productRefJSON `json:"product"`
	OfferingID      string         `json:"offeringId"`
	OriginalOrderID string         `json:"originalOrderId"`
	OriginalItemID  string         `json:"originalItemId"`
}

type productRefJSON struct {
	ID string `json:"id"`
}

// NewTerminationOrder builds the order of a termination: kind termination, state completed (the
// termination is accepted and published, like a purchase is completed once its checkout is), its
// own saga id (no saga runs, but every consumer of the order events keys on one), and the stored
// document {items, terminationDate, note?}.
func NewTerminationOrder(t Termination, now time.Time) ProductOrder {
	items := make([]terminationItemJSON, len(t.Products))
	for i, p := range t.Products {
		items[i] = terminationItemJSON{
			ID: fmt.Sprint(i + 1), Action: ActionDelete, Product: productRefJSON{ID: p.ID}, OfferingID: p.OfferingID,
			OriginalOrderID: p.OrderID, OriginalItemID: p.OrderItemID,
		}
	}
	doc := map[string]any{"items": items, "terminationDate": now.UTC().Truncate(time.Microsecond)}
	if t.Note != "" {
		doc["note"] = t.Note
	}
	// Strings, a time and plain structs: marshalling cannot fail.
	cart, _ := json.Marshal(doc)
	return ProductOrder{
		ID: uuid.NewString(), SagaID: uuid.NewString(), CustomerID: t.CustomerID, State: StateCompleted,
		Kind: KindTermination, Cart: cart, CreatedAt: now.UTC(),
	}
}

// TerminationIDs returns the ids of the products a termination order ends, from its stored items.
func TerminationIDs(order ProductOrder) []string {
	var doc struct {
		Items []terminationItemJSON `json:"items"`
	}
	_ = json.Unmarshal(order.Cart, &doc)
	ids := make([]string, len(doc.Items))
	for i, it := range doc.Items {
		ids[i] = it.Product.ID
	}
	return ids
}

// FulfilmentOpen is the OrderFilter.Fulfilment value for an order whose service order has not
// reached a final state: no report yet, acknowledged or inProgress.
const FulfilmentOpen = "open"

// OrderFilter narrows the operator's list of orders. The zero value selects every order.
type OrderFilter struct {
	// Kind is KindPurchase or KindTermination; empty is both.
	Kind string
	// Fulfilment is one fulfilment state (acknowledged, inProgress, completed, failed,
	// cancelled) or FulfilmentOpen; empty is any.
	Fulfilment string
	// Before keeps the orders created before it; the zero time keeps every date. With
	// Fulfilment = FulfilmentOpen it finds the orders whose service order has been running too long.
	Before time.Time
}

// Valid reports whether the filter names a known kind and fulfilment state.
func (f OrderFilter) Valid() bool {
	switch f.Kind {
	case "", KindPurchase, KindTermination:
	default:
		return false
	}
	switch f.Fulfilment {
	case "", FulfilmentOpen, FulfilmentAcknowledged, FulfilmentInProgress, FulfilmentCompleted, FulfilmentFailed, FulfilmentCancelled:
		return true
	}
	return false
}

// TerminationFailed reports whether the order is a termination whose service order failed: the
// product has ended in Product Inventory and Billing but its service stays configured and its
// resources are kept, and only an operator can finish the take-down.
func (o ProductOrder) TerminationFailed() bool {
	return o.Kind == KindTermination && o.Fulfilment != nil && o.Fulfilment.Fallout()
}
