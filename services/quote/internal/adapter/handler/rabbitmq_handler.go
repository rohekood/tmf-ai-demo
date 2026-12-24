// Package handler adapts RabbitMQ events and the TMF648 REST API to the quote use cases.
package handler

import (
	"context"

	"tmf/pkg/rabbitmq"
	"tmf/services/quote/internal/core/domain"
	"tmf/services/quote/internal/core/ports"
)

// EventHandler consumes the events Quote reacts to.
type EventHandler struct{ uc ports.QuoteUseCase }

// NewEventHandler wires the handler to its use case.
func NewEventHandler(uc ports.QuoteUseCase) *EventHandler { return &EventHandler{uc: uc} }

// HandleCartPriced handles evt.cart.session.priced (docs/interfaces/quote.json): it records the
// priced cart. A payload that can never be processed (not JSON, no cart id) is dead-lettered
// (rabbitmq.Permanent) instead of retried; any other failure is returned so the message is
// redelivered (the upsert is idempotent and ordered by cart version).
func (h *EventHandler) HandleCartPriced(ctx context.Context, payload []byte) error {
	cart, err := domain.ParsePricedCart(payload)
	if err != nil {
		// ParsePricedCart fails only with ErrInvalidEvent, which no redelivery can fix.
		return rabbitmq.Permanent(err)
	}
	return h.uc.CartPriced(ctx, cart)
}

// HandleCartUpdated handles evt.cart.session.updated (docs/interfaces/quote.json): it records the
// version the cart reached, so a quote is refused while Pricing has not yet priced it. A payload
// that can never be processed is dead-lettered; a database failure is retried (the upsert is
// idempotent and keeps the highest version).
func (h *EventHandler) HandleCartUpdated(ctx context.Context, payload []byte) error {
	cartID, version, err := domain.ParseCartUpdated(payload)
	if err != nil {
		return rabbitmq.Permanent(err)
	}
	return h.uc.CartUpdated(ctx, cartID, version)
}
