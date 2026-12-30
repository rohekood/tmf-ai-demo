package handler_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/adapter/handler"
	"tmf/services/order-management/internal/core/domain"
)

const ticketOrderID = "3f0c1d6e-52a1-4a63-9d84-0e6d0c7a9b11"

func ticketEvent(source, code, orderID string) []byte {
	return []byte(fmt.Sprintf(`{"troubleTicket":{"id":"t-1","source":%q,"status":"resolved","resolutionCode":%q,"orderId":%q}}`, source, code, orderID))
}

// An orderHeld ticket resolved approved or rejected is the credit review decision: it applies the
// review through the use case, once per order (the use case is idempotent), and names the ticket.
func TestHandleTicketResolved_AppliesTheReviewOfAHeldOrdersTicket(t *testing.T) {
	for _, code := range []string{"approved", "rejected"} {
		t.Run(code, func(t *testing.T) {
			uc := &fakeUC{}
			require.NoError(t, handler.NewOrderHandler(uc).HandleTicketResolved(context.Background(), ticketEvent("orderHeld", code, ticketOrderID)))
			assert.Equal(t, []domain.ReviewCommand{{OrderID: ticketOrderID, Decision: code, Reason: "assurance ticket t-1"}}, uc.reviews)
		})
	}
}

// The review is a write of the system, not of the operator whose id the event carries: the audit
// identity and the answer's headers carry no user.
func TestHandleTicketResolved_ReviewsAsTheSystem(t *testing.T) {
	uc := &fakeUC{}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "operator-7")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, "operator-7")
	require.NoError(t, handler.NewOrderHandler(uc).HandleTicketResolved(ctx, ticketEvent("orderHeld", "approved", ticketOrderID)))
	require.Len(t, uc.reviewCtx, 1)
	assert.Equal(t, "system.test", audituser.FromContext(uc.reviewCtx[0], "system.test"))
	assert.Equal(t, "operator-7", audituser.FromContext(ctx, "system.test"), "the caller's context is untouched")
}

// Other tickets and other codes change nothing and are not errors.
func TestHandleTicketResolved_IgnoresWhatIsNotAReviewDecision(t *testing.T) {
	for name, payload := range map[string][]byte{
		"a service order ticket":                  ticketEvent("serviceOrderFailed", "approved", ticketOrderID),
		"a manual ticket":                         ticketEvent("manual", "approved", ticketOrderID),
		"another resolution code":                 ticketEvent("orderHeld", "withdrawn", ticketOrderID),
		"no resolution code":                      ticketEvent("orderHeld", "", ticketOrderID),
		"a code of another case":                  ticketEvent("orderHeld", "Approved", ticketOrderID),
		"a ticket that is no JSON object of ours": []byte(`{"troubleTicket":{"id":"t-2"}}`),
	} {
		t.Run(name, func(t *testing.T) {
			uc := &fakeUC{}
			require.NoError(t, handler.NewOrderHandler(uc).HandleTicketResolved(context.Background(), payload))
			assert.Empty(t, uc.reviews)
		})
	}
}

func TestHandleTicketResolved_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	for _, tc := range []struct {
		name      string
		payload   []byte
		err       error
		permanent bool
	}{
		{"not JSON", []byte("{"), nil, true},
		{"no ticket id", []byte(`{"troubleTicket":{"source":"manual"}}`), nil, true},
		{"an empty body", []byte(`{}`), nil, true},
		{"an order id that is no UUID", ticketEvent("orderHeld", "approved", "x"), domain.ErrInvalidCommand, true},
		{"an unknown order", ticketEvent("orderHeld", "approved", ticketOrderID), domain.ErrNotFound, true},
		{"a transient failure", ticketEvent("orderHeld", "rejected", ticketOrderID), boom, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewOrderHandler(&fakeUC{err: tc.err}).HandleTicketResolved(context.Background(), tc.payload)
			require.Error(t, err)
			assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), "permanent: %v", err)
		})
	}
}
