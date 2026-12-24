// Package handler adapts RabbitMQ messages to the pricing use cases.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/core/ports"
)

// PricingHandler consumes the events Pricing reacts to.
type PricingHandler struct {
	priceUC    ports.PriceCartUseCase
	catalogUC  ports.SyncCatalogUseCase
	customerUC ports.SyncCustomerUseCase
}

// NewPricingHandler wires the handler to its use cases.
func NewPricingHandler(priceUC ports.PriceCartUseCase, catalogUC ports.SyncCatalogUseCase, customerUC ports.SyncCustomerUseCase) *PricingHandler {
	return &PricingHandler{priceUC: priceUC, catalogUC: catalogUC, customerUC: customerUC}
}

// cartUpdatedEvent is the subset of the cart (evt.cart.session.updated carries the whole cart)
// that Pricing needs.
type cartUpdatedEvent struct {
	ID         string `json:"id"`
	CustomerID string `json:"customerId"`
	Version    int    `json:"version"`
	Items      []struct {
		ID         string `json:"id"`
		OfferingID string `json:"offeringId"`
		Quantity   int    `json:"quantity"`
	} `json:"items"`
}

// HandleCartUpdated handles evt.cart.session.updated. A payload that can never be processed is
// dead-lettered (rabbitmq.Permanent) instead of retried.
func (h *PricingHandler) HandleCartUpdated(ctx context.Context, payload []byte) error {
	var event cartUpdatedEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return rabbitmq.Permanent(err)
	}
	if event.ID == "" {
		return rabbitmq.Permanent(errors.New("cart updated event has no id"))
	}
	session := domain.CartSession{CartID: event.ID, CustomerID: event.CustomerID, Version: event.Version}
	for _, item := range event.Items {
		session.Items = append(session.Items, domain.CartItem{ID: item.ID, OfferingID: item.OfferingID, Quantity: item.Quantity})
	}
	return h.priceUC.PriceCart(ctx, session)
}

// catalogOfferingEvent is the subset of the catalog's ProductOffering event
// ({"productOffering": {...}}, published by product-catalog-management) Pricing needs.
type catalogOfferingEvent struct {
	ProductOffering *struct {
		ID                   string `json:"id"`
		ProductOfferingPrice []struct {
			PriceType string `json:"priceType"`
			Price     struct {
				Unit  string  `json:"unit"`
				Value float64 `json:"value"`
			} `json:"price"`
		} `json:"productOfferingPrice"`
	} `json:"productOffering"`
}

// Price types in the order Pricing prefers them for the unit price: the recurring charge is
// the headline price of a subscription, a one-time price the fallback. Usage prices are never
// a unit price.
var unitPriceTypes = []string{"recurring", "one_time"}

// HandleCatalogEvent handles evt.catalog.offering.* and keeps the price replica current.
func (h *PricingHandler) HandleCatalogEvent(ctx context.Context, payload []byte) error {
	var event catalogOfferingEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return rabbitmq.Permanent(err)
	}
	if rk, _ := ctx.Value(rabbitmq.ContextKeyRoutingKey).(string); strings.HasSuffix(rk, ".deleted") {
		// A delete carries only {id}; carts already holding the offering keep their price.
		slog.InfoContext(ctx, "Ignoring catalog offering delete event", "routingKey", rk)
		return nil
	}
	o := event.ProductOffering
	if o == nil || o.ID == "" {
		return rabbitmq.Permanent(errors.New("catalog offering event has no productOffering.id"))
	}
	for _, t := range unitPriceTypes {
		for _, p := range o.ProductOfferingPrice {
			if p.PriceType == t {
				return h.catalogUC.SyncOffering(ctx, o.ID, p.Price.Value, p.Price.Unit)
			}
		}
	}
	return rabbitmq.Permanent(fmt.Errorf("catalog offering %s has no recurring or one_time price", o.ID))
}

// customerEvent is the subset of the customer (evt.customer.created|updated carries the whole
// customer) that Pricing needs: the "tier" characteristic.
type customerEvent struct {
	ID              string `json:"id"`
	Characteristics []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"characteristics"`
}

// HandleCustomerEvent handles evt.customer.created|updated and keeps the tier replica current.
// A customer without a "tier" characteristic is Standard, as customer-management answers.
func (h *PricingHandler) HandleCustomerEvent(ctx context.Context, payload []byte) error {
	var event customerEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return rabbitmq.Permanent(err)
	}
	if event.ID == "" {
		return rabbitmq.Permanent(errors.New("customer event has no id"))
	}
	tier := domain.TierStandard
	for _, c := range event.Characteristics {
		if c.Name == "tier" {
			tier = c.Value
			break
		}
	}
	return h.customerUC.SyncCustomerTier(ctx, event.ID, tier)
}
