package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/customer-management/internal/domain"
)

// errMissingReply: a request that names no reply destination can never be answered, however
// often it is redelivered, so it is dead-lettered at once.
var errMissingReply = rabbitmq.Permanent(errors.New("missing replyTo or correlationId in context"))

// RPCHandler handles RPC requests for customer management
type RPCHandler struct {
	repo      domain.Repository
	publisher rabbitmq.Publisher
	logger    *slog.Logger
}

// NewRPCHandler creates a new RPC handler
func NewRPCHandler(repo domain.Repository, publisher rabbitmq.Publisher, logger *slog.Logger) *RPCHandler {
	return &RPCHandler{
		repo:      repo,
		publisher: publisher,
		logger:    logger,
	}
}

// HandleGetCustomer handles the query.customer.get RPC request
func (h *RPCHandler) HandleGetCustomer(ctx context.Context, payload []byte) error {
	var req struct {
		CustomerID string `json:"customerId"`
		// Contact asks for the customer's contact in the reply: "email" adds the address. Without
		// it the reply holds no personal data (Pricing, Recommendation and Assurance never ask).
		Contact string `json:"contact"`
	}

	if err := json.Unmarshal(payload, &req); err != nil {
		return fmt.Errorf("failed to unmarshal request: %w", err)
	}

	h.logger.InfoContext(ctx, "Getting customer for pricing", "customerId", req.CustomerID)
	// fmt.Printf("DEBUG: HandleGetCustomer called with id='%s'\n", req.CustomerID)

	// Get customer from repository
	customer, err := h.repo.GetCustomer(ctx, req.CustomerID)
	if err != nil {
		// An unknown customer is an expected answer (callers probe ids), not a service fault.
		level := slog.LevelError
		if errors.Is(err, domain.ErrNotFound) {
			level = slog.LevelInfo
		}
		h.logger.Log(ctx, level, "Failed to get customer", "customerId", req.CustomerID, "error", err)
		// Reply with error to avoid client timeout
		return h.replyError(ctx, err)
	}

	// Extract tier from customer characteristics
	tier := extractTier(customer)
	segment := extractSegment(customer)

	// Create response with tier information
	response := map[string]any{
		"id":      customer.ID,
		"tier":    tier,
		"segment": segment,
		"status":  customer.Status,
		// partyType is the party type the customer was onboarded with (Individual or Organization,
		// "" when none was recorded): the B2C/B2B classification of consumers of this reply, e.g.
		// Customer Engagement's loyalty points basis. Additive; tier and segment are unchanged.
		"partyType": customer.PartyType,
	}
	if req.Contact == "email" {
		// The e-mail channel of Customer Engagement resolves the address here at send time (it never
		// stores it). Only asked for, never logged: the log line above names the customer id only.
		// "" when the customer has no usable e-mail contact medium.
		response["email"] = emailOf(customer, time.Now())
	}

	// fmt.Printf("DEBUG: Sending response object: %v\n", response)

	// Send RPC reply
	replyTo := ctx.Value(rabbitmq.ContextKeyReplyTo)
	correlationID := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID)

	if replyTo == nil || correlationID == nil {
		return errMissingReply
	}

	return h.publisher.PublishToQueue(ctx, replyTo.(string), correlationID.(string), response)
}

// replyError sends the standard error envelope for the read handler; the raw error is logged
// (a NOT_FOUND at Info), never sent.
func (h *RPCHandler) replyError(ctx context.Context, err error) error {
	replyTo := ctx.Value(rabbitmq.ContextKeyReplyTo)
	correlationID := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID)

	if replyTo == nil || correlationID == nil {
		return errMissingReply
	}

	errResponse := logAndReplyRead(ctx, correlationID.(string), err)
	// Publisher marshals the body
	return h.publisher.PublishToQueue(ctx, replyTo.(string), correlationID.(string), errResponse)
}

// emailOf returns the customer's e-mail address: a contact medium of type Email that is valid at
// now, the preferred one first, else the earliest created; "" when there is none.
func emailOf(c *domain.Customer, now time.Time) string {
	best, found := domain.ContactMedium{}, false
	for _, m := range c.ContactMediums {
		if !strings.EqualFold(m.MediumType, "email") || strings.TrimSpace(m.Value) == "" ||
			m.ValidForStart.After(now) || (m.ValidForEnd != nil && !m.ValidForEnd.After(now)) {
			continue
		}
		if !found || (m.Preferred && !best.Preferred) || (m.Preferred == best.Preferred && m.CreatedAt.Before(best.CreatedAt)) {
			best, found = m, true
		}
	}
	return strings.TrimSpace(best.Value)
}

// extractTier extracts tier from customer characteristics
func extractTier(customer *domain.Customer) string {
	for _, char := range customer.Characteristics {
		if char.Name == "tier" {
			return char.Value
		}
	}
	return "Standard" // Default tier
}

// extractSegment extracts segment from customer market segments
func extractSegment(customer *domain.Customer) string {
	if len(customer.MarketSegments) > 0 {
		return customer.MarketSegments[0].Name
	}
	return "Residential" // Default segment
}

// BindRPCHandlers binds RPC handlers to the consumer
func (h *RPCHandler) BindRPCHandlers(consumer rabbitmq.Consumer) error {
	// Bind query.customer.get
	if err := consumer.Subscribe("query.customer.get", h.HandleGetCustomer); err != nil {
		return fmt.Errorf("failed to bind query.customer.get: %w", err)
	}

	h.logger.Info("Customer RPC handlers bound successfully")
	return nil
}
