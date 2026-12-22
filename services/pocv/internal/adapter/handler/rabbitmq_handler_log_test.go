package handler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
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
		startSaga:               func(context.Context, string, string) error { return errors.New("db down") },
		handleInventoryReserved: func(context.Context, string) error { return errors.New("db down") },
	}
	ctx := context.Background()

	buf := captureSlog(t)
	h := NewRabbitMQHandler(ok, &mockPublisher{})
	_ = h.HandleSubmitOrder(ctx, []byte(`{"cartId":"c1"}`))
	assertLogged(t, buf.String(), "level=INFO", `msg="POCV: saga started"`, "cart_id=c1")

	buf.Reset()
	_ = h.HandleSubmitOrder(ctx, []byte(`{"cartId":"c1","sagaId":"not-a-uuid"}`))
	assertLogged(t, buf.String(), "level=WARN", `msg="POCV: dropping order command with malformed sagaId"`, "saga_id=not-a-uuid")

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
	assertLogged(t, buf.String(), "level=WARN", `msg="POCV: dropping order created event without a sagaId"`)

	buf.Reset()
	_ = h.HandleOrderCreated(ctx, []byte(`{"sagaId":"s1","orderId":"o1"}`))
	assertLogged(t, buf.String(), `msg="POCV: dropping order created event with malformed orderId"`, "saga_id=s1", "order_id=o1")
}
