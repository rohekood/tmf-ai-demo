package app_test

import (
	"context"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/porttest"
	"tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/topologytest"
	"tmf/services/pocv/internal/app"
)

// TestRun_ConsumedQueuesMatchDefinitions runs Run with its default config and a recording
// constructor: the queues it consumes must be the expected ones and be provisioned in
// scripts/rabbitmq/definitions.json.
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}
	var rec topologytest.Recorder
	defer app.SetConstructors(nil, func(c *amqp.Connection, ex, q string, opts ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
		return rec.NewConsumerWithConnection(c, ex, q, opts...)
	})()

	cfg := app.DefaultConfig()
	cfg.DatabaseURL, cfg.RabbitMQURL = pgConnStr, rabbitURL(t)
	cfg.HealthPort = porttest.Sentinel // a free port (rewritten to 0 at the bind), never the default 8080
	boundProbePort(t)                  // rewrites the sentinel to a kernel-assigned port
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, cfg) }()

	if !rec.Await(3, 60*time.Second) {
		t.Fatalf("consumers recorded: %v", rec.Queues())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v", err)
	}

	topologytest.AssertConsumes(t, &rec, "q.pocv.quote.accepted", "q.pocv.rpc", "q.pocv.saga")
}
