package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/rpc"
	"tmf/services/shopping-cart/internal/core/ports"
)

// NewAddFailureHook returns the dead-letter hook for the cart's command queue. cmd.cart.item.add
// is fire-and-forget (the BFF has answered 202), so when the cart gives up on one the user would
// never learn that the item was not added: the hook reports it as evt.cart.item.add_failed,
// addressed to the user the command came from (the consumed X-User-ID, which the BFF sets from
// the verified token). Other commands on the queue are ignored. A payload that is not an add
// command, or a failure that cannot be recorded, is logged: the message is dead-lettered either
// way, and the event is best effort.
func NewAddFailureHook(reporter ports.AddFailureReporter) rabbitmq.DeadLetterHook {
	return func(ctx context.Context, routingKey string, payload []byte, cause error) {
		if routingKey != rabbitmq.CmdCartItemAdd {
			return
		}
		var cmd struct {
			CartID     string `json:"cartId"`
			OfferingID string `json:"offeringId"`
			Quantity   int    `json:"quantity"`
		}
		if err := json.Unmarshal(payload, &cmd); err != nil || cmd.CartID == "" || cmd.OfferingID == "" {
			slog.WarnContext(ctx, "Add item failure not reported: payload is not an add command", "error", err)
			return
		}
		f := ports.AddFailure{CartID: cmd.CartID, OfferingID: cmd.OfferingID, Quantity: cmd.Quantity, Reason: addFailureReason(cause), Detail: addFailureDetail(cause)}
		if err := reporter.ReportAddFailed(ctx, f); err != nil {
			slog.ErrorContext(ctx, "Add item failure not reported", "cartId", cmd.CartID, "offeringId", cmd.OfferingID, "error", err)
		}
	}
}

// addFailureReason maps the error the add command died of to an evt.cart.item.add_failed reason.
func addFailureReason(err error) string {
	switch {
	case errors.Is(err, ports.ErrPriceNotSynced):
		return ports.AddFailedPriceNotSynced
	case errors.Is(err, rpc.ErrSessionUnavailable):
		return ports.AddFailedSessionExpired
	case errors.Is(err, rpc.ErrSessionMalformed):
		return ports.AddFailedQualificationFault
	case errors.Is(err, ports.ErrOfferingNotInSession):
		return ports.AddFailedOfferingNotInSession
	case errors.Is(err, ports.ErrOfferingNotEligible):
		return ports.AddFailedOfferingNotEligible
	case errors.Is(err, ports.ErrConfigurationInvalid):
		return ports.AddFailedConfigInvalid
	case errors.Is(err, ports.ErrConfiguratorUnavailable):
		return ports.AddFailedConfiguratorDown
	default:
		return ports.AddFailedGeneric
	}
}

// addFailureDetail is the text the user reads for a refused configuration: the configurator's own
// violation messages. Other reasons use their standard message.
func addFailureDetail(err error) string {
	var invalid *ports.ConfigurationInvalidError
	if errors.As(err, &invalid) {
		return invalid.Messages()
	}
	return ""
}
