package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"

	"github.com/google/uuid"
)

// addFailedEvent is the evt.cart.item.add_failed payload (docs/interfaces/shopping-cart.json).
// EventType lets a client that receives events of several kinds on one stream (the BFF's
// /ws/events) tell this one apart; Message is an English fallback for the Reason code.
type addFailedEvent struct {
	EventType  string    `json:"eventType"`
	CartID     string    `json:"cartId"`
	OfferingID string    `json:"offeringId"`
	Quantity   int       `json:"quantity"`
	Reason     string    `json:"reason"`
	Message    string    `json:"message"`
	FailedAt   time.Time `json:"failedAt"`
}

// addFailedMessages is the English text of each reason (the UI renders its own copy by reason).
var addFailedMessages = map[string]string{
	ports.AddFailedPriceNotSynced:       "The price of this offering is not available yet.",
	ports.AddFailedSessionExpired:       "Your availability check has expired.",
	ports.AddFailedQualificationFault:   "The availability check could not be read.",
	ports.AddFailedOfferingNotInSession: "This offering was not part of your availability check.",
	ports.AddFailedOfferingNotEligible:  "This offering is not available at your address.",
	ports.AddFailedConfigInvalid:        "This item cannot be combined with the items in your cart.",
	ports.AddFailedConfiguratorDown:     "The compatibility check is not available right now. Please try again in a moment.",
	ports.AddFailedGeneric:              "The item could not be added to the cart.",
}

type reportAddFailureUseCase struct {
	store ports.EventStore
}

// NewReportAddFailureUseCase returns the reporter that records evt.cart.item.add_failed in the
// outbox, like every other cart event.
func NewReportAddFailureUseCase(store ports.EventStore) ports.AddFailureReporter {
	return &reportAddFailureUseCase{store: store}
}

// ReportAddFailed stores the event with the user (and correlation id) of ctx, which the relay
// attaches as the event's headers.
func (u *reportAddFailureUseCase) ReportAddFailed(ctx context.Context, f ports.AddFailure) error {
	msg, ok := addFailedMessages[f.Reason]
	if !ok {
		f.Reason = ports.AddFailedGeneric
		msg = addFailedMessages[ports.AddFailedGeneric]
	}
	if f.Detail != "" {
		msg = f.Detail
	}
	now := time.Now().UTC()
	payload, _ := json.Marshal(addFailedEvent{
		EventType:  rabbitmq.EvtCartItemAddFailed,
		CartID:     f.CartID,
		OfferingID: f.OfferingID,
		Quantity:   f.Quantity,
		Reason:     f.Reason,
		Message:    msg,
		FailedAt:   now,
	})
	err := u.store.SaveEvents(ctx, []domain.OutboxEvent{{
		ID:        uuid.New().String(),
		Topic:     rabbitmq.EvtCartItemAddFailed,
		Payload:   payload,
		Status:    domain.OutboxStatusPending,
		CreatedAt: now,
	}})
	if err != nil {
		return fmt.Errorf("failed to record add-failed event: %w", err)
	}
	return nil
}
