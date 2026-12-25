package rabbitmq

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// captureLog redirects the default slog logger into the returned buffer for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// A queue bound to several keys has one consumer loop; its log lines must name the key the
// message was delivered with, not the first key that was subscribed.
func TestProcess_LogsTheDeliveryRoutingKey(t *testing.T) {
	buf := captureLog(t)
	c := &rabbitConsumer{queueName: "q.multi", maxRetries: 1, retryBackoff: time.Millisecond, done: make(chan struct{})}
	d := amqp.Delivery{RoutingKey: "evt.second.key"}

	transient := errors.New("transient")
	c.process(d, func(context.Context, []byte) error { return transient })
	c.process(d, func(context.Context, []byte) error { return Permanent(transient) })

	out := buf.String()
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.Contains(line, "queue=q.multi") {
			continue
		}
		if !strings.Contains(line, "routingKey=evt.second.key") {
			t.Errorf("line does not carry the delivery routing key: %s", line)
		}
		if strings.Contains(line, "evt.first.key") {
			t.Errorf("line names the first subscribed topic: %s", line)
		}
	}
	if !strings.Contains(out, "retrying") || !strings.Contains(out, "dead-lettering") {
		t.Fatalf("expected a retry and a dead-letter line, got:\n%s", out)
	}
}
