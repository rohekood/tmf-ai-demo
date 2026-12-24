// Package domain holds the order decomposition entities and rules, free of any framework.
package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// TopicServiceOrderCreate is the routing key (on ex.domain.service) of the command that carries a
// decomposed service order, TMF641 ServiceOrder as a command (docs/interfaces/order-decomposition.json).
const TopicServiceOrderCreate = "cmd.service.order.create"

// Service specification kinds (TMF633 @type of the referred ServiceSpecification).
const (
	TypeCFS = "CustomerFacingServiceSpecification"
	TypeRFS = "ResourceFacingServiceSpecification"
)

// TMF641 order item action and relationship type used by the first slice: every service is added,
// and a customer facing service relies on the resource facing service that realises it.
const (
	ActionAdd   = "add"
	RelReliesOn = "reliesOn"
	idSeparator = "."
)

// ErrInvalidEvent marks an event that can never be processed, however often it is redelivered:
// the caller dead-letters it instead of retrying.
var ErrInvalidEvent = errors.New("invalid order event")

// OrderCompletedEvent is evt.order.management.completed (docs/interfaces/order-management.json):
// the order Order Management completed, with the customer and the items it carries.
type OrderCompletedEvent struct {
	SagaID     string
	OrderID    string
	CustomerID string
	// Items are the order's product order items as a JSON array, exactly as the event carries them.
	Items []byte
}

// Validate rejects an event whose orderId is not a UUID: no decomposition could be keyed to it.
func (e OrderCompletedEvent) Validate() error {
	if _, err := uuid.Parse(e.OrderID); err != nil {
		return fmt.Errorf("%w: orderId %q is not a UUID", ErrInvalidEvent, e.OrderID)
	}
	return nil
}

// ServiceRef names a ServiceSpecification of the service catalog (TMF633) and its kind.
type ServiceRef struct {
	ID   string
	Type string
}

// Rule decomposes one product offering: the customer facing service it maps to, then the resource
// facing services that realise it.
type Rule struct {
	CFS ServiceRef
	RFS []ServiceRef
}

// Rules maps a product offering id to its decomposition rule.
type Rules map[string]Rule

// The service specifications of the broadband first slice, as seeded by services/service-catalog
// (docs/ANALYSIS_BROADBAND.md s.3.2) and mapped by its s.5.2.
const (
	SpecCFSHSI  = "CFS_HSI"
	SpecRFSGPON = "RFS_GPON"
)

// FiberOfferingIDs are the product offerings that decompose to CFS_HSI realised by RFS_GPON: the
// Fiber 1G bundle and its connectivity part (docs/ANALYSIS_BROADBAND.md s.3.1.2).
var FiberOfferingIDs = []string{"PO_FIBER_1G_BUNDLE", "PO_FIBER_SERVICE"}

// DefaultRules returns the rule table of the first slice: every Fiber offering (FiberOfferingIDs
// plus extraFiber, the ids of the catalog's generated offerings) decomposes to CFS_HSI realised by
// RFS_GPON. Any other offering (the Wifi 6 router of the bundle, for one) has no rule yet.
func DefaultRules(extraFiber ...string) Rules {
	rule := Rule{
		CFS: ServiceRef{ID: SpecCFSHSI, Type: TypeCFS},
		RFS: []ServiceRef{{ID: SpecRFSGPON, Type: TypeRFS}},
	}
	rules := Rules{}
	for _, id := range append(append([]string{}, FiberOfferingIDs...), extraFiber...) {
		rules[id] = rule
	}
	return rules
}

// ServiceSpecificationRef is TMF641 ServiceSpecificationRef: the catalog specification a service is
// ordered from.
type ServiceSpecificationRef struct {
	ID           string `json:"id"`
	ReferredType string `json:"@referredType"`
}

// ServiceRefOrValue is the service a service order item adds: the specification only, since the
// service does not exist yet.
type ServiceRefOrValue struct {
	ServiceSpecification ServiceSpecificationRef `json:"serviceSpecification"`
}

// OrderItemRef names another item of the same service order.
type OrderItemRef struct {
	ID string `json:"id"`
}

// OrderItemRelationship is TMF641 OrderItemRelationship.
type OrderItemRelationship struct {
	RelationshipType string       `json:"relationshipType"`
	OrderItem        OrderItemRef `json:"orderItem"`
}

// ServiceOrderItem is one TMF641 ServiceOrderItem, derived from one product order item.
type ServiceOrderItem struct {
	ID string `json:"id"`
	// Action is always add in the first slice.
	Action string `json:"action"`
	// ProductOrderItemID and OfferingID name the product order item the service item came from.
	ProductOrderItemID string                  `json:"productOrderItemId"`
	OfferingID         string                  `json:"offeringId"`
	Service            ServiceRefOrValue       `json:"service"`
	Relationships      []OrderItemRelationship `json:"orderItemRelationship,omitempty"`
}

// ServiceOrder is the TMF641 ServiceOrder the decomposition commands, with the product order that
// caused it.
type ServiceOrder struct {
	// ExternalID and OrderID are the product order's id (TMF641 externalId).
	ExternalID string             `json:"externalId"`
	OrderID    string             `json:"orderId"`
	SagaID     string             `json:"sagaId"`
	CustomerID string             `json:"customerId"`
	Items      []ServiceOrderItem `json:"serviceOrderItem"`
}

// Decomposition is the stored result for one completed order: the service order, and the product
// order items no rule covered.
type Decomposition struct {
	ID           string
	OrderID      string
	SagaID       string
	CustomerID   string
	ServiceOrder ServiceOrder
	// UnmappedItems are the ids of the product order items that decomposed to nothing.
	UnmappedItems []string
	CreatedAt     time.Time
}

// Decompose decomposes the items of a completed order with rules (docs/ANALYSIS_BROADBAND.md
// s.5.2): per product order item with a rule, one CFS service order item that relies on one item
// per RFS of the rule; an item without a rule is listed as unmapped. An item's id is the order
// item's own id, else its position; its service items are numbered <id>.1 (the CFS), <id>.2, ...
// An order whose items are not a JSON array of objects can never be decomposed (ErrInvalidEvent).
func Decompose(o OrderCompletedEvent, rules Rules, now time.Time) (Decomposition, error) {
	var raw []struct {
		ID         string `json:"id"`
		OfferingID string `json:"offeringId"`
	}
	if len(o.Items) > 0 {
		if err := json.Unmarshal(o.Items, &raw); err != nil {
			return Decomposition{}, fmt.Errorf("%w: order %s items: %v", ErrInvalidEvent, o.OrderID, err)
		}
	}
	so := ServiceOrder{ExternalID: o.OrderID, OrderID: o.OrderID, SagaID: o.SagaID, CustomerID: o.CustomerID, Items: []ServiceOrderItem{}}
	unmapped := []string{}
	for i, it := range raw {
		id := it.ID
		if id == "" {
			id = strconv.Itoa(i)
		}
		rule, ok := rules[it.OfferingID]
		if !ok {
			unmapped = append(unmapped, id)
			continue
		}
		so.Items = append(so.Items, serviceItems(id, it.OfferingID, rule)...)
	}
	return Decomposition{
		ID: uuid.NewString(), OrderID: o.OrderID, SagaID: o.SagaID, CustomerID: o.CustomerID,
		ServiceOrder: so, UnmappedItems: unmapped, CreatedAt: now.UTC().Truncate(time.Microsecond),
	}, nil
}

// serviceItems expands one product order item by its rule: the CFS item first, relying on the
// RFS items that follow it.
func serviceItems(productItemID, offeringID string, rule Rule) []ServiceOrderItem {
	item := func(n int, ref ServiceRef) ServiceOrderItem {
		return ServiceOrderItem{
			ID: productItemID + idSeparator + strconv.Itoa(n), Action: ActionAdd,
			ProductOrderItemID: productItemID, OfferingID: offeringID,
			Service: ServiceRefOrValue{ServiceSpecification: ServiceSpecificationRef{ID: ref.ID, ReferredType: ref.Type}},
		}
	}
	cfs := item(1, rule.CFS)
	items := []ServiceOrderItem{cfs}
	for n, ref := range rule.RFS {
		rfs := item(n+2, ref)
		items[0].Relationships = append(items[0].Relationships,
			OrderItemRelationship{RelationshipType: RelReliesOn, OrderItem: OrderItemRef{ID: rfs.ID}})
		items = append(items, rfs)
	}
	return items
}
