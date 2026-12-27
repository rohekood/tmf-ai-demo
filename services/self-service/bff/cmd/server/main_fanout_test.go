package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	amqp "github.com/rabbitmq/amqp091-go"

	rabbitmqpkg "tmf/pkg/rabbitmq"
	"tmf/services/self-service/bff/internal/events"
	httpTransport "tmf/services/self-service/bff/internal/transport/http"
)

// replica is one BFF instance reduced to what /ws/events needs: its own events
// consumer on its own connection (queue "" = the per-replica fan-out queue, or the
// shared queue name), its own hub and its own HTTP server.
type replica struct {
	ts   *httptest.Server
	cons interface{ Close() error }
	lost <-chan *amqp.Error
}

// readyConsumer closes ready once the wrapped consumer's Subscribe has returned, that
// is once the queue is bound and consuming: hub.StartConsumer runs in a goroutine, so a
// test that publishes before this would race the binding and lose the event.
type readyConsumer struct {
	rabbitmqpkg.Consumer
	ready chan struct{}
}

func (c *readyConsumer) Subscribe(topic string, h rabbitmqpkg.ConsumerHandler) error {
	err := c.Consumer.Subscribe(topic, h)
	if err == nil {
		close(c.ready)
	}
	return err
}

func startReplica(t *testing.T, url, queue string) *replica {
	t.Helper()
	inner, lost, err := newEventConsumer(url, "catalog_events", queue)
	if err != nil {
		t.Fatal(err)
	}
	cons := &readyConsumer{Consumer: inner, ready: make(chan struct{})}
	hub := events.NewHub()
	go hub.StartConsumer(cons)
	select {
	case <-cons.ready: // bound and consuming: publishing now cannot miss this replica
	case <-time.After(20 * time.Second):
		t.Fatal("the replica's queue was never bound")
	}
	ts := httptest.NewServer(httpTransport.NewEventsHandler(&mockTokenValidator{}, httpTransport.NewWSUpgrader([]string{"http://localhost:5173"}), hub))
	t.Cleanup(func() { ts.Close(); _ = cons.Close() })
	return &replica{ts: ts, cons: cons, lost: lost}
}

func (r *replica) dial(t *testing.T, token string) *websocket.Conn {
	t.Helper()
	d := websocket.Dialer{Subprotocols: []string{"access_token." + token}}
	conn, _, err := d.Dial("ws"+strings.TrimPrefix(r.ts.URL, "http"), http.Header{"Origin": {"http://localhost:5173"}})
	if err != nil {
		t.Fatalf("dial %s: %v", token, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readMsg(conn *websocket.Conn, wait time.Duration) (string, error) {
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	_, msg, err := conn.ReadMessage()
	return string(msg), err
}

func publisher(t *testing.T, url string) func(exchange, key, body, user string) {
	t.Helper()
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	return func(exchange, key, body, user string) {
		t.Helper()
		err := ch.PublishWithContext(context.Background(), exchange, key, false, false, amqp.Publishing{
			ContentType: "application/json", Body: []byte(body), Headers: amqp.Table{"X-User-ID": user},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// brokerWithExchanges starts a broker and declares the events exchanges the way the
// services do (durable topic).
func brokerWithExchanges(t *testing.T) string {
	t.Helper()
	_, url := startBroker(t)
	declareEvents(t, url)
	return url
}

func declareEvents(t *testing.T, url string) {
	t.Helper()
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	for _, ex := range []string{"catalog_events", "ex.domain.order", "ex.domain.market", "ex.domain.commerce"} {
		if err := ch.ExchangeDeclare(ex, "topic", true, false, false, false, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// Two replicas, one websocket client each (the same user, as a user can be routed
// to either replica): with a per-replica queue both clients receive every event.
func TestEventsFanout_TwoReplicas_EveryWebSocketClientGetsEveryEvent(t *testing.T) {
	url := brokerWithExchanges(t)
	a, b := startReplica(t, url, ""), startReplica(t, url, "")
	clientA, clientB := a.dial(t, "alice"), b.dial(t, "alice")
	other := b.dial(t, "bob")
	publish := publisher(t, url)

	want := []string{`{"n":1}`, `{"n":2}`, `{"n":3}`}
	publish("catalog_events", "evt.catalog.offering.changed", want[0], "user-alice")
	publish("ex.domain.order", "evt.order.saga.status.changed", want[1], "user-alice")
	publish("ex.domain.market", "evt.qual.checked", want[2], "user-alice")
	for name, conn := range map[string]*websocket.Conn{"replica A": clientA, "replica B": clientB} {
		for _, w := range want {
			got, err := readMsg(conn, 20*time.Second)
			if err != nil || got != w {
				t.Fatalf("%s client received %q, %v; want %q", name, got, err, w)
			}
		}
	}
	// Every replica handled every event; the other user's client got none.
	if got, err := readMsg(other, 300*time.Millisecond); err == nil {
		t.Fatalf("bob received alice's event: %q", got)
	}
}

// The same two replicas on the shared durable queue: each event reaches one of
// them only (the bug the per-replica queue fixes), so the two clients together get
// each event once. Pins that shared mode stays single-replica.
func TestEventsShared_TwoReplicas_EachEventReachesOneReplica(t *testing.T) {
	url := brokerWithExchanges(t)
	a, b := startReplica(t, url, "q.bff.events.shared-test"), startReplica(t, url, "q.bff.events.shared-test")
	clientA, clientB := a.dial(t, "alice"), b.dial(t, "alice")
	publish := publisher(t, url)
	// The shared queue is only bound by whoever declared the topology; bind it as the broker definitions do.
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	if err := ch.QueueBind("q.bff.events.shared-test", "evt.#", "catalog_events", false, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		publish("catalog_events", "evt.catalog.changed", `{"n":1}`, "user-alice")
	}
	got := 0
	for _, c := range []*websocket.Conn{clientA, clientB} {
		for {
			if _, err := readMsg(c, 1500*time.Millisecond); err != nil {
				break
			}
			got++
		}
	}
	if got != 6 {
		t.Fatalf("clients received %d events in total, want 6 (each event reaches exactly one replica)", got)
	}
}

// Reconnect: when a replica's connection goes away its exclusive queue goes with it
// (events published meanwhile are lost for it) and the loss is reported so run()
// exits; the restarted replica starts a new queue and receives what comes next.
func TestEventsFanout_ReplicaReconnect_GapEventsLost(t *testing.T) {
	url := brokerWithExchanges(t)
	survivor := startReplica(t, url, "")
	gone := startReplica(t, url, "")
	surviving := survivor.dial(t, "alice")
	publish := publisher(t, url)

	_ = gone.cons.Close() // the replica goes away: its queue is deleted
	select {
	case reason := <-gone.lost:
		if reason != nil {
			t.Fatalf("graceful close reported %v", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connection not closed")
	}
	publish("catalog_events", "evt.catalog.gap", `{"n":"gap"}`, "user-alice")
	if got, err := readMsg(surviving, 20*time.Second); err != nil || got != `{"n":"gap"}` {
		t.Fatalf("the surviving replica must be unaffected: %q, %v", got, err)
	}

	back := startReplica(t, url, "")
	returning := back.dial(t, "alice")
	publish("catalog_events", "evt.catalog.after", `{"n":"after"}`, "user-alice")
	got, err := readMsg(returning, 20*time.Second)
	if err != nil || got != `{"n":"after"}` {
		t.Fatalf("the returned replica got %q, %v; want only the event after the reconnect (the gap event is lost)", got, err)
	}
}

func TestNewEventConsumer_FanoutDeclareFailureReleasesConnection(t *testing.T) {
	_, url := startBroker(t)
	t.Setenv("RABBITMQ_PASSIVE_DECLARE", "true") // the exchanges do not exist
	if _, _, err := newEventConsumer(url, "catalog_events", ""); err == nil {
		t.Fatal("expected a declare error")
	}
}

// A delivery channel the broker closes while the connection stays up is turned into a
// connection loss (the callback closes the connection), so run() exits and the pod
// restarts with a fresh queue.
func TestCloseOnLost_ClosesTheConnection(t *testing.T) {
	_, url := startBroker(t)
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	lost := conn.NotifyClose(make(chan *amqp.Error, 1))
	closeOnLost(conn)(errors.New("channel lost"))
	select {
	case reason := <-lost:
		_ = reason
	case <-time.After(10 * time.Second):
		t.Fatal("the connection was not closed")
	}
	if !conn.IsClosed() {
		t.Fatal("connection still open")
	}
}
