package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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

	require.True(t, rec.Await(5, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.order.management", "q.order.management.fulfilment", "q.order.management.assurance", "q.workforce.completed", "q.order-management.customer.erasure")
	// The completed field work orders (ex.domain.workforce) feed the one queue Order Management consumes
	// (the installation visit of the product order) and Customer Engagement's appointment-message queue
	// (the customer's visit notification), and nothing else is bound to the event yet.
	assert.Equal(t, []string{"q.customer.engagement.appointments", "q.workforce.completed"}, topologytest.Routes(t, "ex.domain.workforce", "evt.workorder.completed"))
	// The state changes of Service Ordering (ex.domain.service) feed the fulfilment queue, Assurance's own
	// queue (it opens a fallout ticket for a failed service order) and Service Inventory's, and nothing else.
	assert.Equal(t, []string{"q.assurance.service", "q.order.management.fulfilment", "q.service.inventory"}, topologytest.Routes(t, "ex.domain.service", "evt.service.order.state.changed"))
	// The resolved tickets of Assurance (ex.domain.assurance) feed Order Management's own queue (the credit
	// review of a held order), with its dead-letter chain, and Service Ordering's (the retry of a failed
	// service order), and nothing else consumes the event.
	assert.Equal(t, []string{"q.order.management.assurance", "q.service.ordering.assurance"}, topologytest.Routes(t, "ex.domain.assurance", "evt.troubleticket.resolved"))
	topologytest.AssertDefinitions(t, "q.order.management.assurance")
	assert.Equal(t, "ex.domain.assurance", assuranceExchange)
	assert.Equal(t, "q.order.management.assurance", assuranceQueue)
	assert.Equal(t, "evt.troubleticket.resolved", evtTroubleTicketResolved)
	// evt.customer.deleted reaches Order Management's own erasure queue (with its dead-letter chain), and
	// the confirmation it publishes reaches Customer Management's completion ledger.
	assert.Contains(t, topologytest.Routes(t, "customer.events", "evt.customer.deleted"), "q.order-management.customer.erasure")
	assert.Equal(t, []string{"q.customer.management.erasure.confirmations"}, topologytest.Routes(t, erasure.ConfirmationExchange, erasure.ConfirmationRoutingKey))
	topologytest.AssertDefinitions(t, "q.order-management.customer.erasure")
	assert.Equal(t, "customer.events", customerExchange)
	assert.Equal(t, "evt.customer.deleted", evtCustomerDeleted)
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops every
// cmd.order.management.create and the saga waits for its timeout, and a missing cancel binding
// loses the compensation of a late order. The queue and its bindings exist from broker start, so
// a cancel queued before the service first runs waits in the queue instead of being lost.
// (TestMain runs the tests in the service directory, hence the relative path.)
func TestDefinitionsBindTheOrderFlow(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs struct {
		Queues []struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"queues"`
		Bindings []struct {
			Source      string `json:"source"`
			Destination string `json:"destination"`
			Key         string `json:"routing_key"`
		} `json:"bindings"`
	}
	require.NoError(t, json.Unmarshal(raw, &defs))
	got := map[string]bool{}
	for _, b := range defs.Bindings {
		got[b.Source+" -> "+b.Destination+" : "+b.Key] = true
	}
	for _, want := range []string{
		"ex.domain.order -> q.order.management : cmd.order.management.create",
		"ex.domain.order -> q.order.management : cmd.order.management.cancel",
		// The credit referral review: the hold of a referred checkout's order and the operator's decision.
		"ex.domain.order -> q.order.management : cmd.order.management.hold",
		"ex.domain.order -> q.order.management : cmd.order.management.review",
		// The saga's COMPLETED status completes the order, which publishes evt.order.management.completed.
		"ex.domain.order -> q.order.management : evt.order.saga.status.changed",
		"q.order.management.dlx -> q.order.management.dlq : ",
		// The service order's state, recorded as the product order's fulfilment.
		"ex.domain.service -> q.order.management.fulfilment : evt.service.order.state.changed",
		"q.order.management.fulfilment.dlx -> q.order.management.fulfilment.dlq : ",
		// The resolved credit review ticket of Assurance decides the review of the held order.
		"ex.domain.assurance -> q.order.management.assurance : evt.troubleticket.resolved",
		"q.order.management.assurance.dlx -> q.order.management.assurance.dlq : ",
		// The completed field work order, recorded as the product order's installation (the queue and its
		// dead-letter chain are provisioned with the exchange by the appointment service's slice).
		"ex.domain.workforce -> q.workforce.completed : evt.workorder.completed",
		"q.workforce.completed.dlx -> q.workforce.completed.dlq : ",
		// The reply: the service publishes it to ex.domain.order, POCV consumes q.pocv.saga.
		"ex.domain.order -> q.pocv.saga : #",
	} {
		assert.True(t, got[want], "definitions.json lacks the binding %s", want)
	}
	dlx := map[string]any{}
	for _, q := range defs.Queues {
		dlx[q.Name] = q.Arguments["x-dead-letter-exchange"]
	}
	assert.Equal(t, "q.order.management.dlx", dlx["q.order.management"])
	assert.Equal(t, "q.order.management.fulfilment.dlx", dlx["q.order.management.fulfilment"])
	assert.Contains(t, dlx, "q.order.management.fulfilment.dlq")
	assert.Equal(t, "q.order.management.assurance.dlx", dlx["q.order.management.assurance"])
	assert.Contains(t, dlx, "q.order.management.assurance.dlq")
	assert.Equal(t, "q.workforce.completed.dlx", dlx["q.workforce.completed"])
	assert.Equal(t, "ex.domain.workforce", workforceExchange)
	assert.Equal(t, "q.workforce.completed", workforceCompletedQueue)
	assert.Equal(t, "evt.workorder.completed", evtWorkOrderCompleted)
	assert.Equal(t, "evt.service.order.state.changed", evtServiceOrderStateChanged)
	assert.Equal(t, "ex.domain.service", serviceExchange)
}
