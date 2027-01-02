package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/testcontainers/testcontainers-go"
	rabbitContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
)

func startBroker(t *testing.T) (*rabbitContainer.RabbitMQContainer, string) {
	t.Helper()
	ctx := context.Background()
	c, err := rabbitContainer.Run(ctx, "rabbitmq:3-management",
		testcontainers.WithWaitStrategy(wait.ForLog("Server startup complete").WithStartupTimeout(90*time.Second)))
	if err != nil {
		t.Fatalf("start rabbitmq: %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(ctx) })
	url, err := c.AmqpURL(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := awaitBroker(url, brokerReadyTimeout); err != nil {
		t.Fatalf("rabbitmq container started but the broker is not ready: %v", err)
	}
	return c, url
}

// TestEventConsumer_BrokerKilled_ReportsLoss kills the broker under a live
// events consumer and expects the loss to surface (with a reason) so run() can exit.
func TestEventConsumer_BrokerKilled_ReportsLoss(t *testing.T) {
	c, url := startBroker(t)
	cons, lost, err := newConsumerFunc(url, "catalog_events", "q.bff.events.test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cons.Close() }()

	ctx := context.Background()
	if err := c.Stop(ctx, nil); err != nil {
		t.Fatalf("stop broker: %v", err)
	}
	select {
	case reason := <-lost:
		if reason == nil {
			t.Fatal("expected a NotifyClose reason for a dropped broker")
		}
		if err := brokerLoss("events consumer", reason); !strings.Contains(err.Error(), "broker connection lost") {
			t.Fatalf("brokerLoss = %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("no loss signalled after the broker was stopped")
	}
}

func TestEventConsumer_CloseReleasesConnection(t *testing.T) {
	_, url := startBroker(t)
	cons, lost, err := newConsumerFunc(url, "catalog_events", "q.bff.events.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := cons.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case reason := <-lost:
		if reason != nil {
			t.Fatalf("graceful close reported %v", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connection not closed by Close")
	}
	// A second Close is harmless.
	if err := cons.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

func TestEventConsumer_DeclareFailureReleasesConnection(t *testing.T) {
	_, url := startBroker(t)
	t.Setenv("RABBITMQ_PASSIVE_DECLARE", "true") // the exchange does not exist
	if _, _, err := newConsumerFunc(url, "missing_exchange", "q"); err == nil {
		t.Fatal("expected a declare error")
	}
}

// The events connection carries a connection_name so the broker UI can tell it
// from the RPC connection.
func TestDialNamed_SetsConnectionName(t *testing.T) {
	_, url := startBroker(t)
	conn, err := dialNamed(url, eventsConnectionName)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if got := conn.Config.Properties["connection_name"]; got != "tmf-bff-events" {
		t.Fatalf("connection_name = %v", got)
	}
	if _, err := dialNamed("amqp://guest:guest@127.0.0.1:1/", "x"); err == nil {
		t.Fatal("expected a dial error")
	}
}

// importDefinitions loads the shared broker topology (scripts/rabbitmq/definitions.json)
// through the management API, as the compose stack and production provision it.
func importDefinitions(t *testing.T, c *rabbitContainer.RabbitMQContainer) {
	t.Helper()
	defs, err := os.ReadFile("../../../../../scripts/rabbitmq/definitions.json")
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := c.PortEndpoint(context.Background(), "15672/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, endpoint+"/api/definitions", bytes.NewReader(defs))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("guest", "guest")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		t.Fatalf("importing definitions: %s", resp.Status)
	}
}

// TestRun_EventsChain_BrokerToUserWebSocket exercises the whole /ws/events chain
// against a real broker provisioned from definitions.json (queue and bindings are
// only checked, never declared, as in production): an event published on the order
// exchange with X-User-ID travels q.bff.events -> events consumer -> hub -> the
// websocket of that user, and reaches no other user. Events outside the narrowed
// bindings (evt.order.saga.#, evt.qual.#, evt.cart.item.add_failed) are never delivered.
func TestRun_EventsChain_BrokerToUserWebSocket(t *testing.T) {
	c, url := startBroker(t)
	importDefinitions(t, c)

	stubDeps(t)
	newConsumerFunc = newEventConsumer      // the real consumer on the real broker
	t.Setenv("EVENTS_QUEUE_MODE", "shared") // the queue q.bff.events and its bindings come from definitions.json
	t.Setenv("RABBITMQ_PASSIVE_DECLARE", "true")
	t.Setenv("RABBITMQ_URL", url)
	t.Setenv("WS_ALLOWED_ORIGINS", "http://localhost:5173")
	var handler http.Handler
	listening := make(chan bool)
	listenAndServeFunc = func(srv *http.Server) error {
		handler = srv.Handler
		listening <- true
		return http.ErrServerClosed
	}
	done := make(chan error, 1)
	go func() { done <- run() }()
	<-listening

	ts := httptest.NewServer(handler)
	defer ts.Close()
	dial := func(token string) *websocket.Conn {
		t.Helper()
		d := websocket.Dialer{Subprotocols: []string{"access_token." + token}}
		conn, _, err := d.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ws/events", http.Header{"Origin": {"http://localhost:5173"}})
		if err != nil {
			t.Fatalf("dial %s: %v", token, err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	alice, bob := dial("alice"), dial("bob")

	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	publish := func(exchange, key, body, user string) {
		t.Helper()
		err := ch.PublishWithContext(context.Background(), exchange, key, false, false, amqp.Publishing{
			ContentType: "application/json",
			Body:        []byte(body),
			Headers:     amqp.Table{"X-User-ID": user},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Not bound to q.bff.events: must never be delivered.
	publish("ex.domain.order", "evt.order.created", `{"sagaId":"ignored"}`, "user-alice")
	publish("ex.domain.market", "evt.catalog.changed", `{"sagaId":"ignored"}`, "user-alice")
	// Bound: delivered to alice only (the queue holds them until the consumer starts).
	publish("ex.domain.order", "evt.order.saga.status.changed", `{"sagaId":"s1","status":"PROCESSING"}`, "user-alice")
	publish("ex.domain.market", "evt.qual.checked", `{"sessionId":"q1"}`, "user-alice")
	// A cart add that failed after the 202 reaches the user it came from, and only them; one with
	// no user is delivered to nobody; other cart events are not bound.
	publish("ex.domain.commerce", "evt.cart.item.add_failed", `{"cartId":"c1","reason":"PRICE_NOT_SYNCED"}`, "user-alice")
	publish("ex.domain.commerce", "evt.cart.item.add_failed", `{"cartId":"c2","reason":"PRICE_NOT_SYNCED"}`, "")
	publish("ex.domain.commerce", "evt.cart.session.updated", `{"cartId":"ignored"}`, "user-alice")

	read := func(conn *websocket.Conn, wait time.Duration) (string, error) {
		_ = conn.SetReadDeadline(time.Now().Add(wait))
		_, msg, err := conn.ReadMessage()
		return string(msg), err
	}
	for _, want := range []string{`{"sagaId":"s1","status":"PROCESSING"}`, `{"sessionId":"q1"}`, `{"cartId":"c1","reason":"PRICE_NOT_SYNCED"}`} {
		got, err := read(alice, 30*time.Second)
		if err != nil || got != want {
			t.Fatalf("alice received %q, %v; want %q", got, err, want)
		}
	}
	// Alice has received both, so the hub handled them all: bob must have nothing.
	if got, err := read(bob, 500*time.Millisecond); err == nil {
		t.Fatalf("bob received another user's event: %q", got)
	}

	interruptSelf(t)
	if err := <-done; err != nil {
		t.Errorf("run() = %v", err)
	}
}
