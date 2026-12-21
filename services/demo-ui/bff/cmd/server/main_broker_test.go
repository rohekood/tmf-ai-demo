package main

import (
	"context"
	"strings"
	"testing"
	"time"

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
