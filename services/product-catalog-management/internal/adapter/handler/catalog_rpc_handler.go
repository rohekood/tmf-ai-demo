package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"tmf/pkg/rabbitmq"
	"tmf/services/product-catalog-management/internal/core/ports"
)

// errMissingReply: a request that names no reply destination can never be answered, however
// often it is redelivered, so it is dead-lettered at once.
var errMissingReply = rabbitmq.Permanent(errors.New("missing replyTo or correlationId in context"))

type CatalogRPCHandler struct {
	offeringRepo ports.ProductOfferingRepository
	publisher    rabbitmq.Publisher
	logger       *slog.Logger
}

func NewCatalogRPCHandler(offeringRepo ports.ProductOfferingRepository, publisher rabbitmq.Publisher, logger *slog.Logger) *CatalogRPCHandler {
	return &CatalogRPCHandler{
		offeringRepo: offeringRepo,
		publisher:    publisher,
		logger:       logger,
	}
}

func (h *CatalogRPCHandler) HandleGetOffering(ctx context.Context, payload []byte) error {
	var req struct {
		OfferingID string `json:"offeringId"`
	}

	if err := json.Unmarshal(payload, &req); err != nil {
		return fmt.Errorf("failed to unmarshal request: %w", err)
	}

	h.logger.InfoContext(ctx, "Getting offering for pricing", "offeringId", req.OfferingID)

	offering, err := h.offeringRepo.Get(ctx, req.OfferingID)
	if err != nil {
		h.logger.ErrorContext(ctx, "Failed to get offering", "offeringId", req.OfferingID, "error", err)
		return h.replyError(ctx, err)
	}

	var basePrice = 100.0
	var currency = "EUR"

	if len(offering.ProductOfferingPrice) > 0 {
		basePrice = offering.ProductOfferingPrice[0].Price.Value
		currency = offering.ProductOfferingPrice[0].Price.Unit
	}

	response := map[string]any{
		"id":        offering.ID,
		"name":      offering.Name,
		"basePrice": basePrice,
		"currency":  currency,
	}

	replyTo := ctx.Value(rabbitmq.ContextKeyReplyTo)
	correlationID := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID)

	if replyTo == nil || correlationID == nil {
		return errMissingReply
	}

	return h.publisher.PublishToQueue(ctx, replyTo.(string), correlationID.(string), response)
}

func (h *CatalogRPCHandler) HandleGetOffersByCategory(ctx context.Context, payload []byte) error {
	var req struct {
		Category string `json:"category"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return fmt.Errorf("failed to unmarshal request: %w", err)
	}

	h.logger.InfoContext(ctx, "Getting offers by category", "category", req.Category)

	filters := map[string]any{
		"category": req.Category,
	}

	offerings, err := h.offeringRepo.List(ctx, filters)
	if err != nil {
		h.logger.ErrorContext(ctx, "Failed to list offerings", "category", req.Category, "error", err)
		return fmt.Errorf("failed to list offerings: %w", err)
	}

	type offerResponse struct {
		ID              string            `json:"id"`
		Name            string            `json:"name"`
		Characteristics map[string]string `json:"characteristics"`
	}

	var response []offerResponse
	for _, o := range offerings {
		response = append(response, offerResponse{
			ID:              o.ID,
			Name:            o.Name,
			Characteristics: map[string]string{},
		})
	}

	replyTo := ctx.Value(rabbitmq.ContextKeyReplyTo)
	correlationID := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID)

	if replyTo == nil || correlationID == nil {
		return errMissingReply
	}

	return h.publisher.PublishToQueue(ctx, replyTo.(string), correlationID.(string), response)
}

func (h *CatalogRPCHandler) HandleListOfferings(ctx context.Context, _ []byte) error {
	offerings, err := h.offeringRepo.List(ctx, nil)
	if err != nil {
		h.logger.ErrorContext(ctx, "Failed to list offerings", "error", err)
		return h.replyError(ctx, err)
	}

	replyTo := ctx.Value(rabbitmq.ContextKeyReplyTo)
	correlationID := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID)
	if replyTo == nil || correlationID == nil {
		return errMissingReply
	}
	return h.publisher.PublishToQueue(ctx, replyTo.(string), correlationID.(string), offerings)
}

func (h *CatalogRPCHandler) replyError(ctx context.Context, err error) error {
	replyTo := ctx.Value(rabbitmq.ContextKeyReplyTo)
	correlationID := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID)

	if replyTo == nil || correlationID == nil {
		return errMissingReply
	}

	if code, _ := classifyError(err); code == CodeInternal {
		h.logger.ErrorContext(ctx, "Internal error handling request", "error", err, "correlation_id", correlationID)
	}
	errResponse := errorReply(err)
	return h.publisher.PublishToQueue(ctx, replyTo.(string), correlationID.(string), errResponse)
}

func (h *CatalogRPCHandler) BindRPCHandlers(consumer rabbitmq.Consumer) error {
	if err := consumer.Subscribe("query.catalog.offering.#", h.HandleDispatch); err != nil {
		return fmt.Errorf("failed to bind query.catalog.offering.#: %w", err)
	}

	h.logger.Info("Catalog RPC handlers bound successfully")
	return nil
}

func (h *CatalogRPCHandler) HandleDispatch(ctx context.Context, payload []byte) error {
	routingKey, ok := ctx.Value(rabbitmq.ContextKeyRoutingKey).(string)
	if !ok {
		return rabbitmq.Permanent(errors.New("routing key not found in context"))
	}

	switch routingKey {
	case "query.catalog.offering.get":
		return h.HandleGetOffering(ctx, payload)
	case "query.catalog.offering.by_category":
		return h.HandleGetOffersByCategory(ctx, payload)
	case "query.catalog.offering.list":
		return h.HandleListOfferings(ctx, payload)
	default:
		h.logger.DebugContext(ctx, "Ignoring unknown RPC routing key", "key", routingKey)
		return nil
	}
}
