package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/rpc"
	"tmf/services/shopping-cart/internal/core/ports"

	"github.com/google/uuid"
)

type CartHandler struct {
	manageUC  ports.ManageItemsUseCase
	priceUC   ports.UpdatePriceUseCase
	syncUC    ports.SyncCatalogUseCase
	repo      ports.CartRepository // Added for Query
	publisher rabbitmq.Publisher   // Added for RPC Reply
}

func NewCartHandler(
	manageUC ports.ManageItemsUseCase,
	priceUC ports.UpdatePriceUseCase,
	syncUC ports.SyncCatalogUseCase,
	repo ports.CartRepository,
	pub rabbitmq.Publisher,
) *CartHandler {
	return &CartHandler{
		manageUC:  manageUC,
		priceUC:   priceUC,
		syncUC:    syncUC,
		repo:      repo,
		publisher: pub,
	}
}

// HandleAddItem handles cmd.cart.item.add
func (h *CartHandler) HandleAddItem(ctx context.Context, payload []byte) error {
	var cmd struct {
		CartID                 string `json:"cartId"`
		CustomerID             string `json:"customerId,omitempty"`
		OfferingID             string `json:"offeringId"`
		Quantity               int    `json:"quantity"`
		QualificationSessionID string `json:"qualificationSessionId,omitempty"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return err
	}
	if cmd.CartID == "" || cmd.OfferingID == "" {
		return rabbitmq.Permanent(errors.New("add item command needs cartId and offeringId"))
	}
	if cmd.Quantity <= 0 {
		return rabbitmq.Permanent(fmt.Errorf("add item command quantity must be positive, got %d", cmd.Quantity))
	}

	// The cart stores the customer in a uuid column and Pricing prices by it: a value that is not
	// a uuid can never be stored, so it is dead-lettered instead of retried.
	if cmd.CustomerID != "" {
		if _, err := uuid.Parse(cmd.CustomerID); err != nil {
			return rabbitmq.Permanent(fmt.Errorf("add item command customerId is not a uuid: %w", err))
		}
	}

	slog.InfoContext(ctx, "Adding item to cart",
		"cartId", cmd.CartID,
		"offeringId", cmd.OfferingID,
		"qualificationSessionId", cmd.QualificationSessionID)
	err := h.manageUC.AddItem(ctx, cmd.CartID, cmd.CustomerID, cmd.OfferingID, cmd.QualificationSessionID, cmd.Quantity)
	if errors.Is(err, rpc.ErrSessionMalformed) {
		// A reply that is not a session is a service fault or rollout skew, not an expired
		// session: it stays retryable (bounded retry, then the DLQ) but is logged under its own
		// message so it is not mistaken for an expiry.
		slog.WarnContext(ctx, "Item not added: qualification session reply malformed",
			"cartId", cmd.CartID,
			"offeringId", cmd.OfferingID,
			"qualificationSessionId", cmd.QualificationSessionID,
			"error", err)
		return err
	}
	if errors.Is(err, rpc.ErrSessionUnavailable) {
		// cmd.cart.item.add is fire-and-forget (the BFF has already answered 202), so no
		// reply can reach the UI; log the expired session as its own outcome.
		slog.WarnContext(ctx, "Item not added: qualification session expired or unknown",
			"cartId", cmd.CartID,
			"offeringId", cmd.OfferingID,
			"qualificationSessionId", cmd.QualificationSessionID)
		// An expired or unknown session never comes back: dead-letter at once.
		return rabbitmq.Permanent(err)
	}
	return err
}

// priceUpdateMessage is the cmd.cart.price.update payload the Pricing service sends
// (docs/design/03_cart_pricing_flow.md s.3.3). Discounts, which Pricing lists to explain a unit
// price, are stored as priceAlteration beside the resulting unit price and the oneTime fee.
type priceUpdateMessage struct {
	CartID     string `json:"cartId"`
	ForVersion int    `json:"forVersion"`
	ItemPrices []struct {
		ItemID    string   `json:"itemId"`
		UnitPrice float64  `json:"unitPrice"`
		Currency  string   `json:"currency"`
		TaxRate   *float64 `json:"taxRate"`
		Discounts []struct {
			Name   string  `json:"name"`
			Amount float64 `json:"amount"`
		} `json:"discounts"`
		OneTime *struct {
			UnitPrice float64 `json:"unitPrice"`
			TaxRate   float64 `json:"taxRate"`
			NetAmount float64 `json:"netAmount"`
			TaxAmount float64 `json:"taxAmount"`
		} `json:"oneTime"`
	} `json:"itemPrices"`
	// TotalPrice.Amount is the GROSS total (net + VAT); NetAmount, TaxAmount and TaxRate explain it.
	TotalPrice struct {
		Amount    float64 `json:"amount"`
		NetAmount float64 `json:"netAmount"`
		TaxAmount float64 `json:"taxAmount"`
		TaxRate   float64 `json:"taxRate"`
		Currency  string  `json:"currency"`
		// OneTime is the total of the one-time fees (an install fee): absent when no item has one.
		OneTime *struct {
			Amount    float64 `json:"amount"`
			NetAmount float64 `json:"netAmount"`
			TaxAmount float64 `json:"taxAmount"`
			TaxRate   float64 `json:"taxRate"`
		} `json:"oneTime"`
	} `json:"totalPrice"`
}

// HandleUpdatePrice handles cmd.cart.price.update, the Pricing service's answer to
// evt.cart.session.updated. It carries the cart version it priced (forVersion): the use case
// drops an answer for a version the cart has moved past, because a newer
// evt.cart.session.updated, and so a newer price, is already on its way. A payload that can
// never be processed is dead-lettered (rabbitmq.Permanent) instead of retried.
func (h *CartHandler) HandleUpdatePrice(ctx context.Context, payload []byte) error {
	var msg priceUpdateMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		return rabbitmq.Permanent(err)
	}
	if msg.CartID == "" {
		return rabbitmq.Permanent(errors.New("price update command needs cartId"))
	}
	cmd := ports.UpdateCartPriceCommand{
		CartID:     msg.CartID,
		ForVersion: msg.ForVersion,
		Total:      msg.TotalPrice.Amount,
		Net:        msg.TotalPrice.NetAmount,
		Tax:        msg.TotalPrice.TaxAmount,
		TaxRate:    msg.TotalPrice.TaxRate,
		Currency:   msg.TotalPrice.Currency,
	}
	if o := msg.TotalPrice.OneTime; o != nil {
		cmd.OneTime = &ports.OneTimeTotal{Total: o.Amount, Net: o.NetAmount, Tax: o.TaxAmount, TaxRate: o.TaxRate}
	}
	for _, p := range msg.ItemPrices {
		dto := ports.ItemPriceDTO{ItemID: p.ItemID, UnitAmount: p.UnitPrice, Currency: p.Currency, TaxRate: p.TaxRate}
		if o := p.OneTime; o != nil {
			dto.OneTime = &ports.OneTimeItemPrice{UnitAmount: o.UnitPrice, TaxRate: o.TaxRate, NetAmount: o.NetAmount, TaxAmount: o.TaxAmount}
		}
		for _, d := range p.Discounts {
			dto.Discounts = append(dto.Discounts, ports.DiscountDTO{Name: d.Name, Amount: d.Amount})
		}
		cmd.Items = append(cmd.Items, dto)
	}
	return h.priceUC.UpdatePrice(ctx, cmd)
}

// catalogOfferingEvent is the subset of the catalog's ProductOffering event
// ({"productOffering": {...}}, published by product-catalog-management) the cart needs.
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

// Price types, in the order the cart prefers them for its unit price: the recurring
// charge is the headline price of a subscription; a one-time price is the fallback.
// Usage prices are never a unit price.
var cartPriceTypes = []string{"recurring", "one_time"}

// HandleCatalogEvent handles evt.catalog.offering.* (created/updated/deleted).
// Payloads that can never be processed are returned as rabbitmq.Permanent so they are
// dead-lettered instead of retried.
func (h *CartHandler) HandleCatalogEvent(ctx context.Context, payload []byte) error {
	var event catalogOfferingEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return err
	}
	if rk, _ := ctx.Value(rabbitmq.ContextKeyRoutingKey).(string); strings.HasSuffix(rk, ".deleted") {
		// Delete events carry only {id}; the cart keeps its price row for existing carts.
		slog.InfoContext(ctx, "Ignoring catalog offering delete event", "routingKey", rk)
		return nil
	}
	o := event.ProductOffering
	if o == nil || o.ID == "" {
		return rabbitmq.Permanent(errors.New("catalog offering event has no productOffering.id"))
	}
	for _, t := range cartPriceTypes {
		for _, p := range o.ProductOfferingPrice {
			if p.PriceType == t {
				return h.syncUC.SyncOffering(ctx, o.ID, p.Price.Value, p.Price.Unit)
			}
		}
	}
	return rabbitmq.Permanent(fmt.Errorf("catalog offering %s has no recurring or one_time price", o.ID))
}

// HandleRemoveItem handles cmd.cart.item.remove, an RPC from the BFF: it replies once the
// removal is committed, so the UI's refetch sees the item gone, and replies with an error
// envelope when the cart does not exist; that command is acked after the NOT_FOUND reply (no
// dead-letter entry: the caller already has its answer). A redelivered remove (item already
// gone) is an idempotent success and is answered like the first one; a reply that fails to
// publish returns the error so the redelivery retries it. A request without replyTo can never be answered and
// is dead-lettered before the database is touched, as for HandleGetCart.
func (h *CartHandler) HandleRemoveItem(ctx context.Context, payload []byte) error {
	var cmd struct {
		CartID string `json:"cartId"`
		ItemID string `json:"itemId"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return err
	}

	if cmd.CartID == "" || cmd.ItemID == "" {
		return rabbitmq.Permanent(errors.New("remove item command needs cartId and itemId"))
	}

	replyTo, _ := ctx.Value(rabbitmq.ContextKeyReplyTo).(string)
	if replyTo == "" {
		slog.ErrorContext(ctx, "Missing ReplyTo in RPC request - cannot reply", "cartId", cmd.CartID, "itemId", cmd.ItemID)
		return rabbitmq.Permanent(errors.New("remove item request has no replyTo"))
	}
	correlationID, _ := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID).(string)

	slog.InfoContext(ctx, "Removing item from cart", "cartId", cmd.CartID, "itemId", cmd.ItemID)
	if err := h.manageUC.RemoveItem(ctx, cmd.CartID, cmd.ItemID); err != nil {
		if errors.Is(err, ports.ErrCartNotFound) {
			// Tell the caller, then ack: the caller already got its client error, so a
			// dead-letter entry per stale click would be noise. Only a reply that cannot be
			// sent returns the error (retryable), so the caller is never left to time out.
			reply := map[string]string{"error": "cart not found", "code": "NOT_FOUND"}
			return h.publisher.PublishToQueue(ctx, replyTo, correlationID, reply)
		}
		return err
	}
	return h.publisher.PublishToQueue(ctx, replyTo, correlationID,
		map[string]string{"cartId": cmd.CartID, "itemId": cmd.ItemID, "status": "removed"})
}

// HandleGetCart (RPC Server)
func (h *CartHandler) HandleGetCart(ctx context.Context, payload []byte) error {
	// 1. Parse Request
	var req struct {
		CartID string `json:"cartId"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		slog.ErrorContext(ctx, "Failed to unmarshal GetCart", "error", err)
		return err
	}

	if req.CartID == "" {
		return rabbitmq.Permanent(errors.New("get cart request needs cartId"))
	}

	slog.InfoContext(ctx, "Processing RPC: GetCart", "cartId", req.CartID)

	// 2. Fetch Data. A request that can never be answered (no replyTo) is dead-lettered
	// before the database is touched.
	replyTo, _ := ctx.Value(rabbitmq.ContextKeyReplyTo).(string)
	if replyTo == "" {
		slog.ErrorContext(ctx, "Missing ReplyTo in RPC request - cannot reply", "cartId", req.CartID)
		return rabbitmq.Permanent(errors.New("get cart request has no replyTo"))
	}
	cart, err := h.repo.Get(ctx, req.CartID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to fetch cart", "error", err)
		return err
	}

	// 3. Send Reply
	correlationID, _ := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID).(string)

	// Publish Reply
	return h.publisher.PublishToQueue(ctx, replyTo, correlationID, cart)
}
