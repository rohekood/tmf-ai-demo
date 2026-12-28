package handler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
)

func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func assertLogged(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %s: %s", want, out)
		}
	}
}

func TestRabbitMQHandler_LogsStructuredFields(t *testing.T) {
	ok := &mockSagaUseCase{}
	fail := &mockSagaUseCase{
		startSaga:               func(context.Context, string, string, string) error { return errors.New("db down") },
		handleInventoryReserved: func(context.Context, string) error { return errors.New("db down") },
	}
	ctx := context.Background()

	buf := captureSlog(t)
	h := NewRabbitMQHandler(ok, &mockPublisher{})
	_ = h.HandleSubmitOrder(ctx, []byte(`{"cartId":"c1"}`))
	assertLogged(t, buf.String(), "level=INFO", `msg="POCV: saga started"`, "cart_id=c1")

	buf.Reset()
	_ = h.HandleSubmitOrder(ctx, []byte(`{"cartId":"c1","sagaId":"not-a-uuid"}`))
	assertLogged(t, buf.String(), "level=WARN", `msg="POCV: dead-lettering order command with malformed sagaId"`, "saga_id=not-a-uuid")

	buf.Reset()
	_ = h.HandleSubmitOrder(ctx, []byte(`invalid`))
	assertLogged(t, buf.String(), "level=ERROR", `msg="POCV: error unmarshaling order command"`, "error=")

	buf.Reset()
	hf := NewRabbitMQHandler(fail, &mockPublisher{})
	_ = hf.HandleSubmitOrder(ctx, []byte(`{"cartId":"c1"}`))
	assertLogged(t, buf.String(), "level=ERROR", `msg="POCV: error starting saga"`, `error="db down"`)

	buf.Reset()
	_ = h.HandleInventoryReserved(ctx, []byte(`{"orderId":"o1"}`))
	assertLogged(t, buf.String(), "level=INFO", `msg="POCV: inventory processed"`, "saga_id=o1")

	buf.Reset()
	_ = h.HandleInventoryReserved(ctx, []byte(`invalid`))
	assertLogged(t, buf.String(), `msg="POCV: error unmarshaling inventory event"`)

	buf.Reset()
	_ = hf.HandleInventoryReserved(ctx, []byte(`{"orderId":"o1"}`))
	assertLogged(t, buf.String(), `msg="POCV: error processing inventory reserved"`, `error="db down"`)

	buf.Reset()
	_ = h.HandleOrderCreated(ctx, []byte(`{"orderId":"o1"}`))
	assertLogged(t, buf.String(), "level=WARN", `msg="POCV: dead-lettering order created event without a sagaId"`)

	buf.Reset()
	_ = h.HandleOrderCreated(ctx, []byte(`{"sagaId":"s1","orderId":"o1"}`))
	assertLogged(t, buf.String(), `msg="POCV: dead-lettering order created event with malformed orderId"`, "saga_id=s1", "order_id=o1")
}

func TestHandleSagaEvent_LogsIgnoredRoutingKeyAtDebug(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := NewRabbitMQHandler(&mockSagaUseCase{}, &mockPublisher{})
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, rabbitmq.CmdOrderManagementCancel)
	if err := h.HandleSagaEvent(ctx, []byte(`{}`)); err != nil {
		t.Fatalf("HandleSagaEvent() = %v, want nil", err)
	}
	assertLogged(t, buf.String(), "level=DEBUG", "unhandled routing key", "routing_key=cmd.order.management.cancel")

	buf.Reset()
	ctx = context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, rabbitmq.EvtOrderManagementCreated)
	_ = h.HandleSagaEvent(ctx, []byte(`{}`))
	if strings.Contains(buf.String(), "unhandled routing key") {
		t.Errorf("handled key logged as ignored: %s", buf.String())
	}
}

// TestHandleQuoteAccepted_LogsTheRealOutcome: the log says what the handover did, so a refused
// quote is not reported as a started saga.
func TestHandleQuoteAccepted_LogsTheRealOutcome(t *testing.T) {
	const quoteID = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a33"
	payload := []byte(`{"quoteId":"` + quoteID + `","cartId":"c1","cartVersion":2,"customerId":"u1","items":[{"id":"i1","offeringId":"o1","quantity":1,"unitAmount":10,"currency":"EUR"}],"totals":{"gross":12,"currency":"EUR"}}`)
	for _, tt := range []struct {
		name     string
		handover domain.QuoteHandover
		want     []string
		notWant  string
	}{
		{"started", domain.QuoteHandover{Outcome: domain.QuoteHandoverStarted}, []string{"level=INFO", `msg="POCV: saga started from quote"`, "quote_id=" + quoteID}, ""},
		{"folded", domain.QuoteHandover{Outcome: domain.QuoteHandoverFolded}, []string{"level=INFO", "folded into the cart's running saga", "quote_id=" + quoteID}, "saga started from quote"},
		{"refused", domain.QuoteHandover{Outcome: domain.QuoteHandoverRejected, Reason: domain.QuoteRejectedCreditDeclined}, []string{"level=WARN", "quote handover refused", "reason=" + domain.QuoteRejectedCreditDeclined, "quote_id=" + quoteID}, "saga started from quote"},
		{"already handled", domain.QuoteHandover{Outcome: domain.QuoteHandoverDuplicate}, []string{"level=INFO", "quote handover already handled", "quote_id=" + quoteID}, "saga started from quote"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			buf := captureSlog(t)
			h := NewRabbitMQHandler(&mockSagaUseCase{quoteHandover: tt.handover}, &mockPublisher{})
			if err := h.HandleQuoteAccepted(context.Background(), payload); err != nil {
				t.Fatal(err)
			}
			assertLogged(t, buf.String(), tt.want...)
			if tt.notWant != "" && strings.Contains(buf.String(), tt.notWant) {
				t.Errorf("log claims %q: %s", tt.notWant, buf.String())
			}
		})
	}
}
