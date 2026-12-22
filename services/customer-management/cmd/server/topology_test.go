package main

import (
	"testing"

	"tmf/pkg/rabbitmq/topologytest"
)

// TestNewRPCConsumer_QueueMatchesDefinitions builds the RPC consumer through the real
// constructor func main passes to run, with a recording constructor underneath: the queue it
// consumes must be the expected one and be provisioned in scripts/rabbitmq/definitions.json.
func TestNewRPCConsumer_QueueMatchesDefinitions(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	c, err := newRPCConsumer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	topologytest.AssertConsumes(t, &rec, "customer_rpc_queue")
}
