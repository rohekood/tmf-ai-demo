package handler_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/adapter/handler"
	"tmf/services/service-ordering/internal/core/domain"
)

const (
	ticketID      = "8f14e45f-ceea-467a-9575-1d1f4b2a2b11"
	serviceOrder1 = "c4ca4238-a0b9-4382-8dcc-509a6f75849b"
)

func ticketEvent(source, code, serviceOrderID string) []byte {
	return []byte(fmt.Sprintf(`{"troubleTicket":{"id":%q,"source":%q,"status":"resolved","resolutionCode":%q,"orderId":"p-1","serviceOrderId":%q}}`,
		ticketID, source, code, serviceOrderID))
}

// A serviceOrderFailed ticket resolved with retry asks for the retry of its service order.
func TestHandleTicketResolved_RetriesTheFailedOrderOfAFalloutTicket(t *testing.T) {
	svc := &fakeSvc{}
	require.NoError(t, handler.NewEvents(svc).HandleTicketResolved(context.Background(), ticketEvent("serviceOrderFailed", "retry", serviceOrder1)))
	assert.Equal(t, []domain.RetryCommand{{TicketID: ticketID, ServiceOrderID: serviceOrder1}}, svc.gotRetries)
}

// The retry is a write of the system, not of the operator whose id the event carries.
func TestHandleTicketResolved_RetriesAsTheSystem(t *testing.T) {
	svc := &fakeSvc{}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "operator-7")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, "operator-7")
	require.NoError(t, handler.NewEvents(svc).HandleTicketResolved(ctx, ticketEvent("serviceOrderFailed", "retry", serviceOrder1)))
	require.Len(t, svc.gotRetryCtx, 1)
	assert.Equal(t, "system.test", audituser.FromContext(svc.gotRetryCtx[0], "system.test"))
	assert.Equal(t, "operator-7", audituser.FromContext(ctx, "system.test"), "the caller's context is untouched")
}

// Other tickets and other codes change nothing and are not errors.
func TestHandleTicketResolved_IgnoresWhatIsNotARetry(t *testing.T) {
	for name, payload := range map[string][]byte{
		"a credit review ticket":  ticketEvent("orderHeld", "retry", serviceOrder1),
		"a manual ticket":         ticketEvent("manual", "retry", serviceOrder1),
		"another resolution code": ticketEvent("serviceOrderFailed", "fixed-by-hand", serviceOrder1),
		"no resolution code":      ticketEvent("serviceOrderFailed", "", serviceOrder1),
		"a code of another case":  ticketEvent("serviceOrderFailed", "Retry", serviceOrder1),
		"a ticket without source": []byte(fmt.Sprintf(`{"troubleTicket":{"id":%q}}`, ticketID)),
	} {
		t.Run(name, func(t *testing.T) {
			svc := &fakeSvc{}
			require.NoError(t, handler.NewEvents(svc).HandleTicketResolved(context.Background(), payload))
			assert.Empty(t, svc.gotRetries)
		})
	}
}

func TestHandleTicketResolved_ErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		payload   []byte
		err       error
		permanent bool
	}{
		{"not JSON", []byte("{"), nil, true},
		{"an empty body", []byte(`{}`), nil, true},
		{"no ticket id", []byte(`{"troubleTicket":{"source":"manual"}}`), nil, true},
		{"an invalid command", ticketEvent("serviceOrderFailed", "retry", "x"), domain.ErrInvalidRequest, true},
		{"an unknown service order", ticketEvent("serviceOrderFailed", "retry", serviceOrder1), domain.ErrNotFound, true},
		{"a transient failure", ticketEvent("serviceOrderFailed", "retry", serviceOrder1), errBoom, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewEvents(&fakeSvc{err: tc.err}).HandleTicketResolved(context.Background(), tc.payload)
			require.Error(t, err)
			assert.Equal(t, tc.permanent, rabbitmq.IsPermanent(err), "permanent: %v", err)
		})
	}
}
