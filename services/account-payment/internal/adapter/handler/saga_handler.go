package handler

import (
	"context"
	"encoding/json"
	"log/slog"

	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
)

// The saga's payment contract (docs/interfaces/billing.json): the commands the checkout saga
// (services/pocv) sends on its exchange and the replies it listens for. The routing keys are the
// same ones mock-billing speaks, so the saga does not know which provider answers.
const (
	// SagaExchange is the topic exchange of the order saga: commands in, replies out.
	SagaExchange = "ex.domain.order"

	AuthorizeCommand = rabbitmq.CmdPaymentTransactionAuthorize
	VoidCommand      = rabbitmq.CmdPaymentVoid
)

// Replier publishes the replies. rabbitmq.Publisher is one.
type Replier interface {
	Publish(ctx context.Context, exchange, routingKey string, body any) error
}

// SagaHandler consumes the saga's payment commands and answers each with its event. There is no
// outbox: a command is idempotent per saga id, so a reply that fails to publish returns an error,
// the command is redelivered and the same answer is produced and published again.
type SagaHandler struct {
	uc  ports.UseCase
	out Replier
}

// NewSagaHandler wires the handler to its use case and the publisher of its replies.
func NewSagaHandler(uc ports.UseCase, out Replier) *SagaHandler {
	return &SagaHandler{uc: uc, out: out}
}

// HandleAuthorize handles cmd.payment.transaction.authorize: {sagaId, customerId, amount:{value,
// currency}, paymentMethodToken, description}. The reply is evt.payment.transaction.authorized
// {sagaId, transactionId} or evt.payment.transaction.declined {sagaId, reason}. A command that
// cannot be answered at all (not JSON, no usable saga id) is dead-lettered; one that names a bad
// amount is declined (InvalidAmount); a storage or gateway failure is returned and retried.
func (h *SagaHandler) HandleAuthorize(ctx context.Context, payload []byte) error {
	var cmd struct {
		SagaID             string          `json:"sagaId"`
		CustomerID         string          `json:"customerId"`
		Amount             json.RawMessage `json:"amount"`
		PaymentMethodToken string          `json:"paymentMethodToken"`
		Description        string          `json:"description"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return rabbitmq.Permanent(err)
	}
	sagaID, err := domain.CleanSagaID(cmd.SagaID)
	if err != nil {
		return rabbitmq.Permanent(err)
	}

	currency, minor, err := parseAmount(cmd.Amount)
	if err != nil {
		slog.WarnContext(ctx, "payment command with an invalid amount; declined", "sagaId", sagaID, "error", err)
		return h.reply(ctx, sagaID, domain.SagaPaymentResult{Reason: domain.DeclineInvalidAmount})
	}
	res, err := h.uc.AuthorizeSagaPayment(ctx, domain.SagaPayment{
		SagaID: sagaID, CustomerID: cmd.CustomerID, Currency: currency, AmountMinor: minor,
		PaymentMethodID: cmd.PaymentMethodToken, Description: cmd.Description,
	})
	if err := classify(err); err != nil {
		return err
	}
	slog.InfoContext(ctx, "payment command handled", "sagaId", sagaID, "authorized", res.Authorized, "reason", res.Reason)
	return h.reply(ctx, sagaID, res)
}

// parseAmount reads the {value, currency} object of the command: the value as the text of the JSON
// number (never through a float). A missing, null, negative or too precise value is an error; zero
// is a free cart.
func parseAmount(raw json.RawMessage) (currency string, minor int64, err error) {
	var a struct {
		Value    json.RawMessage `json:"value"`
		Currency string          `json:"currency"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", 0, err
	}
	minor, err = domain.ParseSagaAmount(string(a.Value))
	return a.Currency, minor, err
}

func (h *SagaHandler) reply(ctx context.Context, sagaID string, res domain.SagaPaymentResult) error {
	if res.Authorized {
		return h.out.Publish(ctx, SagaExchange, rabbitmq.EvtPaymentTransactionAuthorized,
			map[string]string{"sagaId": sagaID, "transactionId": res.TransactionID})
	}
	return h.out.Publish(ctx, SagaExchange, rabbitmq.EvtPaymentTransactionDeclined,
		map[string]string{"sagaId": sagaID, "reason": res.Reason})
}

// HandleVoid handles cmd.payment.void: {sagaId, reason}. It always answers evt.payment.voided
// {sagaId, result} (voided, already_voided or not_authorized), also for a repeated void or a saga
// with nothing captured, so the compensation is idempotent and observable.
func (h *SagaHandler) HandleVoid(ctx context.Context, payload []byte) error {
	var cmd struct {
		SagaID string `json:"sagaId"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return rabbitmq.Permanent(err)
	}
	result, err := h.uc.VoidSagaPayment(ctx, cmd.SagaID, cmd.Reason)
	if err := classify(err); err != nil {
		return err
	}
	sagaID, _ := domain.CleanSagaID(cmd.SagaID) // valid, or the use case refused it above
	slog.InfoContext(ctx, "payment void handled", "sagaId", sagaID, "reason", cmd.Reason, "result", result)
	return h.out.Publish(ctx, SagaExchange, rabbitmq.EvtPaymentVoided, map[string]string{"sagaId": sagaID, "result": result})
}
