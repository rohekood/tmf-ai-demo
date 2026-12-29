package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq/topologytest"
)

// TestRun_ConsumedQueuesMatchDefinitions runs the real setup with a recording constructor: the
// queues it consumes must be the expected ones and be provisioned in
// scripts/rabbitmq/definitions.json.
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv) }()

	require.True(t, rec.Await(4, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.cart.catalog.sync", "q.cart.commands", "q.cart.rpc.v2", "q.shopping-cart.customer.erasure")
	// evt.customer.deleted reaches the cart's own erasure queue (with its dead-letter chain), and the
	// confirmation it publishes reaches Customer Management's completion ledger.
	assert.Contains(t, topologytest.Routes(t, "customer.events", "evt.customer.deleted"), "q.shopping-cart.customer.erasure")
	assert.Equal(t, []string{"q.customer.management.erasure.confirmations"}, topologytest.Routes(t, erasure.ConfirmationExchange, erasure.ConfirmationRoutingKey))
	topologytest.AssertDefinitions(t, "q.shopping-cart.customer.erasure")
	assert.Equal(t, "customer.events", customerExchange)
	assert.Equal(t, "evt.customer.deleted", evtCustomerDeleted)
}
