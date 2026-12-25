// Package handler adapts the credit check command, a RabbitMQ request-reply, to the use case.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"tmf/pkg/rabbitmq"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// CmdCreditCheckAssess is the routing key of the credit check command on ex.domain.sales.
const CmdCreditCheckAssess = "cmd.credit.check.assess"

// Codes of the error envelope {"error", "code"} a caller gets instead of a decision.
const (
	codeInvalidRequest = "invalid_request"
	// codeUnsupportedCurrency: no limits are configured for the request's currency, so there is no
	// decision. The BFF turns it into a refusal the customer can read.
	codeUnsupportedCurrency = "unsupported_currency"
	codeInternal            = "internal"
)

// errMissingReply: a request that names no reply destination can never be answered, however
// often it is redelivered, so it is dead-lettered at once.
var errMissingReply = rabbitmq.Permanent(errors.New("missing replyTo or correlationId in context"))

// CreditHandler answers credit check commands.
type CreditHandler struct {
	assess    ports.AssessUseCase
	publisher rabbitmq.Publisher
	logger    *slog.Logger
}

// NewCreditHandler wires the handler to its use case and to the publisher of the replies.
func NewCreditHandler(assess ports.AssessUseCase, publisher rabbitmq.Publisher, logger *slog.Logger) *CreditHandler {
	return &CreditHandler{assess: assess, publisher: publisher, logger: logger}
}

// request is cmd.credit.check.assess. It carries no credit facts: a caller that still sends
// tenureMonths, defaultsLast24Months or arrearsAmount has them ignored (the service reads the
// customer's history from its own store).
type request struct {
	CustomerID    string  `json:"customerId"`
	MonthlyAmount float64 `json:"monthlyAmount"`
	Currency      string  `json:"currency"`
	CartID        string  `json:"cartId"`
	OrderID       string  `json:"orderId"`
}

type response struct {
	CustomerID string          `json:"customerId"`
	Decision   domain.Decision `json:"decision"`
	Score      int             `json:"score"`
	Reasons    []domain.Reason `json:"reasons"`
	RuleSet    string          `json:"ruleSet"`
}

// HandleCreditCheck handles cmd.credit.check.assess and replies on the caller's reply queue with
// the decision, or with an error envelope when the request is invalid. A failure to publish the
// reply is returned so the consumer retries: assessing only reads the history store, so a
// redelivery is safe.
func (h *CreditHandler) HandleCreditCheck(ctx context.Context, payload []byte) error {
	replyTo, _ := ctx.Value(rabbitmq.ContextKeyReplyTo).(string)
	correlationID, _ := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID).(string)
	if replyTo == "" || correlationID == "" {
		return errMissingReply
	}

	var req request
	if err := json.Unmarshal(payload, &req); err != nil {
		h.logger.WarnContext(ctx, "credit check request is not valid JSON", "error", err)
		return h.publisher.PublishToQueue(ctx, replyTo, correlationID, envelope(codeInvalidRequest, "request is not valid JSON"))
	}
	out, err := h.assess.Assess(ctx, domain.Request(req))
	switch {
	case errors.Is(err, domain.ErrUnsupportedCurrency):
		return h.publisher.PublishToQueue(ctx, replyTo, correlationID, envelope(codeUnsupportedCurrency, err.Error()))
	case errors.Is(err, domain.ErrInvalidApplication):
		return h.publisher.PublishToQueue(ctx, replyTo, correlationID, envelope(codeInvalidRequest, err.Error()))
	case err != nil:
		h.logger.ErrorContext(ctx, "credit check failed", "error", err)
		return h.publisher.PublishToQueue(ctx, replyTo, correlationID, envelope(codeInternal, "internal error"))
	}
	return h.publisher.PublishToQueue(ctx, replyTo, correlationID, response{
		CustomerID: out.CustomerID, Decision: out.Decision, Score: out.Score, Reasons: out.Reasons, RuleSet: out.RuleSet,
	})
}

// envelope is the standard error answer; the raw error is logged, never sent.
func envelope(code, message string) map[string]string {
	return map[string]string{"error": message, "code": code}
}

// Bind subscribes the handler to its command.
func (h *CreditHandler) Bind(consumer rabbitmq.Consumer) error {
	if err := consumer.Subscribe(CmdCreditCheckAssess, h.HandleCreditCheck); err != nil {
		return fmt.Errorf("failed to bind %s: %w", CmdCreditCheckAssess, err)
	}
	return nil
}
