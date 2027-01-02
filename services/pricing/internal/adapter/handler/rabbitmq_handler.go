// Package handler adapts RabbitMQ messages to the pricing use cases.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/core/ports"
)

// PricingHandler consumes the events Pricing reacts to.
type PricingHandler struct {
	priceUC    ports.PriceCartUseCase
	catalogUC  ports.SyncCatalogUseCase
	customerUC ports.SyncCustomerUseCase
	campaignUC ports.SyncCampaignUseCase
}

// NewPricingHandler wires the handler to its use cases.
func NewPricingHandler(priceUC ports.PriceCartUseCase, catalogUC ports.SyncCatalogUseCase, customerUC ports.SyncCustomerUseCase, campaignUC ports.SyncCampaignUseCase) *PricingHandler {
	return &PricingHandler{priceUC: priceUC, catalogUC: catalogUC, customerUC: customerUC, campaignUC: campaignUC}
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
	if err := domain.ValidateID("cart", event.ID); err != nil {
		return rabbitmq.Permanent(err)
	}
	// A cart without a customer is valid (the use case skips it); a customer id that is present
	// but not a UUID can never be priced.
	if event.CustomerID != "" {
		if err := domain.ValidateID("cart customer", event.CustomerID); err != nil {
			return rabbitmq.Permanent(err)
		}
	}
	session := domain.CartSession{CartID: event.ID, CustomerID: event.CustomerID, Version: event.Version}
	for _, item := range event.Items {
		session.Items = append(session.Items, domain.CartItem{ID: item.ID, OfferingID: item.OfferingID, Quantity: item.Quantity})
	}
	return h.priceUC.PriceCart(ctx, session)
}

// catalogOfferingEvent is the subset of the catalog's offering events Pricing needs: the
// ProductOffering of created|updated ({"productOffering": {...}}) or the {"id"} of deleted
// (product-catalog-management).
type catalogOfferingEvent struct {
	ID string `json:"id"`
	// DeletedAt is set by the catalog from its own clock on evt.catalog.offering.deleted and is
	// required there (see the delete branch of HandleCatalogEvent).
	DeletedAt       time.Time `json:"deletedAt"`
	ProductOffering *struct {
		ID                   string          `json:"id"`
		LastUpdate           time.Time       `json:"lastUpdate"`
		ProductOfferingPrice []offeringPrice `json:"productOfferingPrice"`
	} `json:"productOffering"`
}

// offeringPrice is a TMF620 ProductOfferingPrice as far as Pricing reads it.
type offeringPrice struct {
	PriceType string `json:"priceType"`
	// UnitOfMeasure names the usage type of a "usage" price (e.g. "data-mb").
	UnitOfMeasure string `json:"unitOfMeasure"`
	Price         struct {
		Unit string `json:"unit"`
		// Value stays the number's text: a usage price is read as an exact decimal, never a float.
		Value json.Number `json:"value"`
	} `json:"price"`
	// Tax is TMF620 ProductOfferingPrice.tax[]: the TaxItems of the price. Only the
	// taxCategory is read; Pricing owns the rates.
	Tax []taxItem `json:"tax"`
}

// Price types in the order Pricing prefers them for the unit price: the recurring charge is
// the headline price of a subscription, a one-time price the fallback. Usage prices are never
// a unit price.
var unitPriceTypes = []string{priceTypeRecurring, priceTypeOneTime}

// Catalog price types Pricing reads.
const (
	priceTypeRecurring = "recurring"
	priceTypeOneTime   = "one_time"
)

// taxItem is a TMF620 TaxItem of a price; only the category is read, Pricing owns the rates.
type taxItem struct {
	TaxCategory string `json:"taxCategory"`
}

// taxCategory is the first non-blank taxCategory of a price's tax[], trimmed; empty when none.
func taxCategory(items []taxItem) string {
	for _, ti := range items {
		if c := strings.TrimSpace(ti.TaxCategory); c != "" {
			return c
		}
	}
	return ""
}

// priceTypeUsage is the catalog price type of a usage price.
const priceTypeUsage = "usage"

// usagePrices reads the usage prices of an offering: the "usage" entries of its price list, the
// price's unitOfMeasure being the usage type and its value the price of one unit. The first price
// of a usage type wins (like the unit price). An entry that cannot be priced (no or an invalid
// usage type, no currency, an amount that is not a non-negative number with at most six
// decimals) is skipped with a WARN: it never stops the rest of the offering from replicating.
func usagePrices(offeringID string, prices []offeringPrice) []domain.UsagePrice {
	var out []domain.UsagePrice
	seen := map[string]bool{}
	for _, p := range prices {
		if p.PriceType != priceTypeUsage {
			continue
		}
		skip := func(reason string) {
			slog.Warn("skipping a usage price of an offering", "offeringId", offeringID, "usageType", p.UnitOfMeasure, "reason", reason)
		}
		amount, err := domain.ParseUsageAmount(p.Price.Value.String())
		switch {
		case !domain.ValidUsageType(p.UnitOfMeasure):
			skip("unitOfMeasure is not a valid usage type")
		case seen[p.UnitOfMeasure]:
			skip("the usage type has an earlier price")
		case p.Price.Unit == "":
			skip("no currency")
		case err != nil:
			skip(err.Error())
		default:
			seen[p.UnitOfMeasure] = true
			out = append(out, domain.UsagePrice{UsageType: p.UnitOfMeasure, UnitAmount: amount, Currency: p.Price.Unit, TaxCategory: taxCategory(p.Tax)})
		}
	}
	return out
}

// orderingTime is the timestamp that orders a replica write: the producer's own (the offering's
// lastUpdate, the customer's updatedAt) when the event carries one, else the time of receipt,
// which makes an event without one last-write-wins as before.
func orderingTime(producer time.Time) time.Time {
	if producer.IsZero() {
		return time.Now().UTC()
	}
	return producer.UTC()
}

// HandleCatalogEvent handles evt.catalog.offering.* and keeps the price replica current. An
// offering that was deleted, or updated to have no recurring or one_time price, stops pricing
// carts (RemoveOffering): carts that already hold a price keep it, and Pricing answers a cart
// with such an offering with nothing rather than a guess.
func (h *PricingHandler) HandleCatalogEvent(ctx context.Context, payload []byte) error {
	var event catalogOfferingEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return rabbitmq.Permanent(err)
	}
	if rk, _ := ctx.Value(rabbitmq.ContextKeyRoutingKey).(string); strings.HasSuffix(rk, ".deleted") {
		// The delete is ordered by the catalog's deletedAt, so every write to the replica is on
		// the catalog's clock: a delayed or replayed delete cannot beat a newer re-create or
		// re-price, and a catalog clock ahead of Pricing's cannot lose a delete. An event without
		// it (published before the field existed) has no safe order and can never gain one, so
		// it is dead-lettered instead of being stamped with the receipt time.
		if err := domain.ValidateID("catalog offering delete event", event.ID); err != nil {
			return rabbitmq.Permanent(err)
		}
		if event.DeletedAt.IsZero() {
			return rabbitmq.Permanent(errors.New("catalog offering delete event has no deletedAt"))
		}
		if err := h.catalogUC.RemoveUsagePrices(ctx, event.ID, event.DeletedAt.UTC()); err != nil {
			return err
		}
		return h.catalogUC.RemoveOffering(ctx, event.ID, event.DeletedAt.UTC())
	}
	o := event.ProductOffering
	if o == nil {
		return rabbitmq.Permanent(errors.New("catalog offering event has no productOffering"))
	}
	if err := domain.ValidateID("catalog productOffering", o.ID); err != nil {
		return rabbitmq.Permanent(err)
	}
	at := orderingTime(o.LastUpdate)
	// The usage prices are replicated with every offering event (an empty set clears them), and
	// before the unit price so that an offering with usage prices only still stores them.
	usage := usagePrices(o.ID, o.ProductOfferingPrice)
	if err := h.catalogUC.SyncUsagePrices(ctx, o.ID, usage, at); err != nil {
		return err
	}
	for _, t := range unitPriceTypes {
		for _, p := range o.ProductOfferingPrice {
			if p.PriceType == t {
				amount, _ := p.Price.Value.Float64()
				price := domain.ListPrice{OfferingID: o.ID, Amount: amount, Currency: p.Price.Unit, TaxCategory: taxCategory(p.Tax), UpdatedAt: at}
				if t == priceTypeRecurring {
					// The first one_time price next to the recurring winner is the offering's fee.
					for _, f := range o.ProductOfferingPrice {
						if f.PriceType == priceTypeOneTime {
							fee, _ := f.Price.Value.Float64()
							if f.Price.Unit != price.Currency {
								// Warned here, once per catalog change, rather than on every reprice of a cart
								// holding the offering: a fee that cannot be totalled with the recurring price
								// (and so with the cart) is not replicated. The catalog rejects it at write time.
								slog.Warn("not replicating a one-time fee outside the recurring price currency", "offeringId", o.ID, "feeCurrency", f.Price.Unit, "currency", price.Currency)
							} else {
								price.OneTime = &domain.OneTimeFee{Amount: fee, Currency: f.Price.Unit, TaxCategory: taxCategory(f.Tax)}
							}
							break
						}
					}
				}
				return h.catalogUC.SyncOffering(ctx, price)
			}
		}
	}
	return h.catalogUC.RemoveOffering(ctx, o.ID, at)
}

// customerEvent is the subset of the customer (evt.customer.created|updated carries the whole
// customer) that Pricing needs: the "tier" characteristic and
// the country of the postal address (the tax region).
type customerEvent struct {
	ID              string    `json:"id"`
	UpdatedAt       time.Time `json:"updatedAt"`
	Characteristics []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"characteristics"`
	ContactMediums []struct {
		MediumType string `json:"mediumType"`
		Preferred  bool   `json:"preferred"`
		Country    string `json:"country"`
	} `json:"contactMediums"`
}

// country is the tax region of the customer: the country of the preferred postal address that
// names one, else of the first postal address that does (TMF629 contactMedium / TMF632
// geographicAddress country). Empty when there is none.
func (e customerEvent) country() string {
	first := ""
	for _, m := range e.ContactMediums {
		c := strings.TrimSpace(m.Country)
		if c == "" || !strings.EqualFold(strings.TrimSpace(m.MediumType), "postal") {
			continue
		}
		if m.Preferred {
			return c
		}
		if first == "" {
			first = c
		}
	}
	return first
}

// HandleCustomerEvent handles evt.customer.created|updated and keeps the tier replica current.
// A customer without a "tier" characteristic is Standard, as customer-management answers.
func (h *PricingHandler) HandleCustomerEvent(ctx context.Context, payload []byte) error {
	var event customerEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return rabbitmq.Permanent(err)
	}
	if err := domain.ValidateID("customer", event.ID); err != nil {
		return rabbitmq.Permanent(err)
	}
	tier := domain.TierStandard
	for _, c := range event.Characteristics {
		if c.Name == "tier" {
			tier = c.Value
			break
		}
	}
	return h.customerUC.SyncCustomerTier(ctx, event.ID, tier, event.country(), orderingTime(event.UpdatedAt))
}

// campaignEvent is the payload of evt.campaign.created|updated (the whole campaign) and
// evt.campaign.deleted ({"id", "deletedAt"}); see docs/ARCHITECTURE.md of this service.
type campaignEvent struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	DiscountPercent float64   `json:"discountPercent"`
	OfferingIDs     []string  `json:"offeringIds"`
	ValidFrom       time.Time `json:"validFrom"`
	ValidTo         time.Time `json:"validTo"`
	UpdatedAt       time.Time `json:"updatedAt"`
	DeletedAt       time.Time `json:"deletedAt"`
}

// HandleCampaignEvent handles evt.campaign.* and keeps the campaign replica current. A delete is
// ordered by the producer's deletedAt and an event that is not a valid campaign is dead-lettered,
// like the catalog events.
func (h *PricingHandler) HandleCampaignEvent(ctx context.Context, payload []byte) error {
	var event campaignEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return rabbitmq.Permanent(err)
	}
	if rk, _ := ctx.Value(rabbitmq.ContextKeyRoutingKey).(string); strings.HasSuffix(rk, ".deleted") {
		if err := domain.ValidateID("campaign delete event", event.ID); err != nil {
			return rabbitmq.Permanent(err)
		}
		if event.DeletedAt.IsZero() {
			return rabbitmq.Permanent(errors.New("campaign delete event has no deletedAt"))
		}
		return h.campaignUC.RemoveCampaign(ctx, event.ID, event.DeletedAt.UTC())
	}
	c := domain.Campaign{ID: event.ID, Name: event.Name, Percent: event.DiscountPercent, OfferingIDs: event.OfferingIDs,
		ValidFrom: event.ValidFrom.UTC(), ValidTo: event.ValidTo.UTC(), UpdatedAt: orderingTime(event.UpdatedAt)}
	if err := c.Validate(); err != nil {
		return rabbitmq.Permanent(err)
	}
	return h.campaignUC.SyncCampaign(ctx, c)
}
