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

// ServiceSpecificationRef is TMF641 ServiceSpecificationRef: the catalog specification a service is
// ordered from.
type ServiceSpecificationRef struct {
	ID           string `json:"id"`
	ReferredType string `json:"@referredType"`
}

// ServiceRefOrValue is the service a service order item adds: the specification it is ordered
// from, since the service does not exist yet, and the characteristics the order sets for it (the
// matrix of docs/ANALYSIS_BROADBAND.md s.5.2; matrix.go).
type ServiceRefOrValue struct {
	ServiceSpecification  ServiceSpecificationRef `json:"serviceSpecification"`
	ServiceCharacteristic []ServiceCharacteristic `json:"serviceCharacteristic,omitempty"`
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

// Decompose decomposes the items of a completed order with the rules of the catalog
// (docs/ANALYSIS_BROADBAND.md s.5.2): per product order item with a rule, one service order item
// for the service the offering is (a CFS) that relies on one item per RFS of the rule, and the
// matrix characteristics of the item's configuration on the first; an item without a rule is
// listed as unmapped. An item's id is the order item's own id, else its position; its service
// items are numbered <id>.1 (the CFS), <id>.2, ... An order whose items are not a JSON array of
// objects can never be decomposed (ErrInvalidEvent); a catalog that was never loaded cannot
// decompose anything yet (ErrCatalogNotLoaded, transient).
func Decompose(o OrderCompletedEvent, catalog Catalog, now time.Time) (Decomposition, error) {
	var raw []struct {
		ID         string         `json:"id"`
		OfferingID string         `json:"offeringId"`
		Config     map[string]any `json:"productConfig"`
	}
	if len(o.Items) > 0 {
		if err := json.Unmarshal(o.Items, &raw); err != nil {
			return Decomposition{}, fmt.Errorf("%w: order %s items: %v", ErrInvalidEvent, o.OrderID, err)
		}
	}
	if !catalog.Ready {
		return Decomposition{}, ErrCatalogNotLoaded
	}
	so := ServiceOrder{ExternalID: o.OrderID, OrderID: o.OrderID, SagaID: o.SagaID, CustomerID: o.CustomerID, Items: []ServiceOrderItem{}}
	unmapped := []string{}
	for i, it := range raw {
		id := it.ID
		if id == "" {
			id = strconv.Itoa(i)
		}
		rule, ok := catalog.RuleFor(it.OfferingID)
		if !ok {
			unmapped = append(unmapped, id)
			continue
		}
		so.Items = append(so.Items, serviceItems(id, it.OfferingID, rule, it.Config)...)
	}
	return Decomposition{
		ID: uuid.NewString(), OrderID: o.OrderID, SagaID: o.SagaID, CustomerID: o.CustomerID,
		ServiceOrder: so, UnmappedItems: unmapped, CreatedAt: now.UTC().Truncate(time.Microsecond),
	}, nil
}

// serviceItems expands one product order item by its rule: the service's item first, relying on
// the RFS items that follow it, and carrying the matrix characteristics of the configuration.
func serviceItems(productItemID, offeringID string, rule Rule, config map[string]any) []ServiceOrderItem {
	item := func(n int, ref ServiceRef) ServiceOrderItem {
		return ServiceOrderItem{
			ID: productItemID + idSeparator + strconv.Itoa(n), Action: ActionAdd,
			ProductOrderItemID: productItemID, OfferingID: offeringID,
			Service: ServiceRefOrValue{ServiceSpecification: ServiceSpecificationRef{ID: ref.ID, ReferredType: ref.Type}},
		}
	}
	items := []ServiceOrderItem{item(1, rule.Service)}
	items[0].Service.ServiceCharacteristic = MatrixCharacteristics(config, rule.Characteristics)
	for n, ref := range rule.RFS {
		rfs := item(n+2, ref)
		items[0].Relationships = append(items[0].Relationships,
			OrderItemRelationship{RelationshipType: RelReliesOn, OrderItem: OrderItemRef{ID: rfs.ID}})
		items = append(items, rfs)
	}
	return items
}
