package handler_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// brokerReadyTimeout bounds how long a freshly started broker may take to accept its first AMQP
// handshake after the container reports started.
const brokerReadyTimeout = time.Minute

// awaitBroker polls a real AMQP handshake until it succeeds or the deadline passes. The
// container's log-based wait strategy can report ready before the AMQP listener completes a
// handshake on a loaded CI runner, and a shared start-up result is cached, so one early failed
// dial would fail every test that uses the broker.
func awaitBroker(url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, e := amqp.Dial(url)
		if e == nil {
			return conn.Close()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("broker not accepting AMQP connections after %s: %w", timeout, e)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestAwaitBroker_TimesOutWhenUnreachable(t *testing.T) {
	err := awaitBroker("amqp://guest:guest@127.0.0.1:1/", 0)
	if err == nil || !strings.Contains(err.Error(), "not accepting AMQP connections") {
		t.Fatalf("want a broker-not-ready error, got %v", err)
	}
}
